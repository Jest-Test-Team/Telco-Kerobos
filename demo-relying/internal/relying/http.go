package relying

import (
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"
)

// Handler serves the service. It has no login: it is meant for this computer
// only, and refuses other Host names and non-JSON writes so that a web page in
// the same browser cannot drive it.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte("TelcoGuard demo relying service.\n" + Notice + "\n"))
	})
	mux.HandleFunc("POST /payments", s.handleBegin)
	mux.HandleFunc("POST /payments/{txn_id}/verification", s.handleVerification)
	mux.HandleFunc("POST /payments/{txn_id}/finish", s.handleFinish)
	mux.HandleFunc("GET /payments/{txn_id}", s.handleShow)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			http.Error(w, "this service answers only on a loopback name", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			if t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || t != "application/json" {
				http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func replyError(w http.ResponseWriter, err error) {
	status, msg := http.StatusInternalServerError, "internal error; the outcome is unknown. Read the payment before starting another."
	switch {
	case errors.Is(err, errInput):
		status, msg = http.StatusBadRequest, err.Error()
	case errors.Is(err, errConflict):
		status, msg = http.StatusConflict, err.Error()
	case errors.Is(err, errNotFound):
		status, msg = http.StatusNotFound, err.Error()
	default:
		slog.Error("request failed", "error", err)
	}
	reply(w, status, map[string]string{"notice": Notice, "error": msg})
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"notice": Notice, "error": "invalid request body"})
		return false
	}
	return true
}

func (s *Service) handleBegin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AmountMinor int64  `json:"amount_minor"`
		Currency    string `json:"currency"`
		Payee       string `json:"payee"`
	}
	if !readBody(w, r, &in) {
		return
	}
	a, err := s.Begin(r.Context(), in.AmountMinor, in.Currency, in.Payee)
	if err != nil {
		replyError(w, err)
		return
	}
	reply(w, http.StatusCreated, map[string]any{
		"notice": Notice, "txn_id": a.TxnID, "purpose": a.Purpose, "audience": s.Audience,
		"transaction": map[string]string{"id": a.TxnID, "digest": a.Digest, "expires_at": a.ExpiresAt.Format(time.RFC3339)},
	})
}

func (s *Service) handleVerification(w http.ResponseWriter, r *http.Request) {
	var in struct {
		VerificationID string `json:"verification_id"`
	}
	if !readBody(w, r, &in) {
		return
	}
	if err := s.SetVerification(r.Context(), r.PathValue("txn_id"), in.VerificationID); err != nil {
		replyError(w, err)
		return
	}
	reply(w, http.StatusOK, map[string]string{"notice": Notice, "txn_id": r.PathValue("txn_id"), "verification_id": in.VerificationID})
}

func (s *Service) handleFinish(w http.ResponseWriter, r *http.Request) {
	var in struct {
		VerificationID string `json:"verification_id"`
	}
	if !readBody(w, r, &in) {
		return
	}
	o, err := s.Finish(r.Context(), r.PathValue("txn_id"), in.VerificationID)
	if err != nil {
		replyError(w, err)
		return
	}
	reply(w, http.StatusOK, o)
}

var page = template.Must(template.New("payment").Parse(`<!doctype html>
<meta charset="utf-8"><title>Pretend payment</title>
<h1>{{.Notice}}</h1>
<p>{{.A.TxnID}}: {{.A.AmountMinor}} (minor units) {{.A.Currency}} to {{.A.Payee}}</p>
<p><strong>{{.Status}}</strong></p>
{{with .A.LastOutcome}}<p>{{.Message}}</p>
<table border="1" cellpadding="6">
<tr><th>Offline check (this service)</th><th>Online verify (TelcoGuard)</th></tr>
<tr><td>{{.Offline.Status}}{{if .Offline.Detail}} at step {{.Offline.Step}}: {{.Offline.Reason}} ({{.Offline.Detail}}){{end}}</td>
<td>{{.Online.Status}}{{if .Online.Error}}: {{.Online.Error}}{{end}}{{if .Online.Reasons}}: {{range .Online.Reasons}}{{.}} {{end}}{{end}}</td></tr>
</table>{{end}}
`))

func (s *Service) handleShow(w http.ResponseWriter, r *http.Request) {
	a, err := s.Action(r.Context(), r.PathValue("txn_id"))
	if err != nil {
		replyError(w, err)
		return
	}
	// If the paying call's outcome could not be stored, an older one remains.
	if a.DoneAt != nil && a.LastOutcome != nil && a.LastOutcome.State != StatePaid {
		a.LastOutcome = nil
	}
	status := "Not paid."
	switch {
	case a.DoneAt != nil:
		status = "Pretend payment made."
	case a.DroppedAt != nil:
		status = "Not paid and dropped: " + a.DropReason
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	if err := page.Execute(w, map[string]any{"Notice": Notice, "A": a, "Status": status}); err != nil {
		slog.Error("page", "error", err)
	}
}
