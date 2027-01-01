// Package api is the public HTTP API of docs/api/openapi.yaml.
package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

const maxBody = 64 << 10

// databaseRetry is the Retry-After, in seconds, of a 503 for a database that cannot be reached. The other 503s (the
// kill switch, no provider, no signer) promise no time and carry none.
const databaseRetry = 5

type API struct {
	Core *core.Service
	Log  *slog.Logger
	// TrustedProxies are the peers whose X-Forwarded-For names the caller; none by default.
	TrustedProxies []netip.Prefix
}

var (
	vrfR     = regexp.MustCompile(`^vrf_[0-9a-f]{32}$`)
	bindingR = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	idemR    = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	bearerR  = regexp.MustCompile(`^Bearer tg_([0-9a-f]{12})_([0-9a-f]{64})$`)
)

type answer struct {
	status int
	body   []byte
}

type problem struct {
	Type              string       `json:"type"`
	Title             string       `json:"title"`
	Status            int          `json:"status"`
	Code              string       `json:"code"`
	Detail            string       `json:"detail,omitempty"`
	RequestID         string       `json:"request_id"`
	LimitScope        string       `json:"limit_scope,omitempty"`
	RetryAfter        int          `json:"retry_after_seconds,omitempty"`
	AttemptsRemaining *int         `json:"attempts_remaining,omitempty"`
	Winner            *core.Winner `json:"winning_decision,omitempty"`
}

type requestID struct{}

func (a *API) fail(ctx context.Context, err error) answer {
	var p *core.Problem
	if !errors.As(err, &p) {
		p = &core.Problem{Status: 500, Code: "internal_error"}
		var lost core.CountersError
		if unavailable(err) || errors.As(err, &lost) {
			p = &core.Problem{Status: 503, Code: "service_unavailable", RetryAfter: databaseRetry}
		}
		a.Log.Error("request failed", "request_id", ctx.Value(requestID{}), "error", db.Safe(err))
	}
	id, _ := ctx.Value(requestID{}).(string)
	title := strings.ReplaceAll(p.Code, "_", " ")
	title = strings.ToUpper(title[:1]) + title[1:]
	b, _ := json.Marshal(problem{Type: "https://telcoguard.example/problems/" + p.Code, Title: title, Status: p.Status,
		Code: p.Code, Detail: p.Detail, RequestID: id, LimitScope: p.LimitScope, RetryAfter: p.RetryAfter,
		AttemptsRemaining: p.AttemptsRemaining, Winner: p.Winner})
	return answer{p.Status, b}
}

// unavailable tells a database that cannot be reached from a bug.
func unavailable(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		c := pe.Code[:2]
		return c == "08" || c == "53" || c == "57" || c == "40"
	}
	var ne net.Error
	var ce *pgconn.ConnectError
	return errors.As(err, &ne) || errors.As(err, &ce) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) || errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "closed pool") ||
		strings.Contains(err.Error(), "conn closed")
}

func ok(status int, v any, err error) (answer, error) {
	if err != nil {
		return answer{}, err
	}
	b, err := json.Marshal(v)
	return answer{status, b}, err
}

func send(w http.ResponseWriter, a answer) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if a.status >= 400 {
		h.Set("Content-Type", "application/problem+json")
		if a.status == 429 || a.status == 503 {
			var p problem
			if json.Unmarshal(a.body, &p) == nil && p.RetryAfter > 0 {
				h.Set("Retry-After", strconv.Itoa(p.RetryAfter))
			}
		}
	}
	w.WriteHeader(a.status)
	w.Write(a.body)
}

// authenticate finds the caller from the API key and checks the scope. The tenant comes from nowhere else.
func (a *API) authenticate(r *http.Request, scope string) (core.Principal, error) {
	var p core.Principal
	m := bearerR.FindStringSubmatch(r.Header.Get("Authorization"))
	if m == nil {
		return p, core.Fail(401, "unauthorized")
	}
	var mac []byte
	err := a.Core.DB.App.QueryRow(r.Context(), "SELECT tenant_id, secret_hmac, scopes, audiences FROM tg.auth_api_key($1)", m[1]).
		Scan(&p.TenantID, &mac, &p.Scopes, &p.Audiences)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, core.Fail(401, "unauthorized")
	}
	if err != nil {
		return p, err
	}
	if !hmac.Equal(mac, a.Core.Keys.MAC("apikey", m[2])) {
		return p, core.Fail(401, "unauthorized")
	}
	p.KeyID = m[1]
	if !slices.Contains(p.Scopes, scope) {
		return p, core.Fail(403, "forbidden")
	}
	return p, nil
}

func readBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(b) > maxBody {
		return nil, &core.Problem{Status: 400, Code: "invalid_request", Detail: "body"}
	}
	return b, nil
}

// decode reads one JSON object: names are case-sensitive, none unknown and none repeated.
func decode[T any](body []byte) (v T, err error) {
	trimmed := strings.TrimSpace(string(body))
	if !strings.HasPrefix(trimmed, "{") || jsonv2.Unmarshal(body, &v, jsonv2.RejectUnknownMembers(true)) != nil {
		return v, &core.Problem{Status: 400, Code: "invalid_request", Detail: "body"}
	}
	return v, nil
}

// verifyBody reads the verify request. A fault inside the evidence object, a repeated member included, is the
// token's and not the request's: the object is set aside as it is and judged by the verification, which answers
// "malformed". Everything outside it is read as strictly as any request.
func verifyBody(body []byte) (core.VerifyRequest, error) {
	bad := &core.Problem{Status: 400, Code: "invalid_request", Detail: "body"}
	// this walk only finds where each member starts and ends; what is outside the evidence is checked below
	d := jsontext.NewDecoder(bytes.NewReader(body), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	if t, err := d.ReadToken(); err != nil || t.Kind() != '{' {
		return core.VerifyRequest{}, bad
	}
	outside := map[string]jsontext.Value{}
	var evidence jsontext.Value
	for d.PeekKind() != '}' {
		t, err := d.ReadToken()
		if err != nil {
			return core.VerifyRequest{}, bad
		}
		name := t.String()
		value, err := d.ReadValue()
		if _, again := outside[name]; err != nil || again {
			return core.VerifyRequest{}, bad
		}
		outside[name] = value.Clone()
		if name == "evidence" && value.Kind() == '{' {
			evidence, outside[name] = outside[name], jsontext.Value("{}")
		}
	}
	if _, err := d.ReadToken(); err != nil {
		return core.VerifyRequest{}, bad
	}
	if _, err := d.ReadToken(); err != io.EOF {
		return core.VerifyRequest{}, bad
	}
	rest, err := jsonv2.Marshal(outside) // refuses repeated names and invalid text at any depth
	if err != nil {
		return core.VerifyRequest{}, bad
	}
	req, err := decode[core.VerifyRequest](rest)
	if evidence != nil {
		req.Evidence = json.RawMessage(evidence)
	}
	return req, err
}

type call struct {
	ctx     context.Context
	p       core.Principal
	id      string // verification_id from the path
	binding string
	query   string // verification_id from the query (demo inbox)
	body    []byte
}

type op struct {
	name, scope string
	binding     bool
	// authorize makes an operation idempotent: it is asked before an Idempotency-Key is looked at.
	authorize func(call) core.Authorize
	run       func(call) (answer, error)
	// limited operations have limits of their own: when the request rate refuses, they still run up to them so
	// that the answer is the longest wait.
	limited bool
	success int // the status of a successful answer
}

func scopeOnly(call) core.Authorize { return core.ScopeSuffices }

func (a *API) handle(o op) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		out, err := func() (answer, error) {
			p, err := a.authenticate(r, o.scope)
			refusal, gated := a.gate(r, p.TenantID)
			if gated != nil {
				return answer{}, gated
			}
			if refusal.Refused() && (err != nil || !o.limited) {
				return answer{}, refusal.Err()
			}
			if err != nil {
				return answer{}, err
			}
			c := call{ctx: ctx, p: p, id: r.PathValue("verification_id")}
			if strings.Contains(r.Pattern, "{verification_id}") && !vrfR.MatchString(c.id) {
				return answer{}, core.Fail(404, "not_found")
			}
			if o.scope == "demo:inbox" {
				if c.query = r.URL.Query().Get("verification_id"); !vrfR.MatchString(c.query) {
					return answer{}, core.Fail(404, "not_found")
				}
			}
			if o.binding {
				if c.binding = r.Header.Get("TG-Session-Binding"); !bindingR.MatchString(c.binding) {
					return answer{}, &core.Problem{Status: 400, Code: "invalid_request", Detail: "TG-Session-Binding"}
				}
			}
			if r.Method == http.MethodPost {
				if c.body, err = readBody(r); err != nil {
					return answer{}, err
				}
			}
			if refusal.Refused() {
				// no key is claimed and, since the operation stops at its limits, nothing is counted or done
				c.ctx = core.WithRefusal(ctx, refusal)
				_, err := o.run(c)
				var p *core.Problem
				if errors.As(err, &p) && p.Status == 429 {
					return answer{}, err
				}
				return answer{}, refusal.Err()
			}
			if o.authorize == nil {
				return o.run(c)
			}
			key := r.Header.Get("Idempotency-Key")
			if !idemR.MatchString(key) {
				return answer{}, &core.Problem{Status: 400, Code: "invalid_request", Detail: "Idempotency-Key"}
			}
			fingerprint := a.Core.Keys.MAC("idempotency", r.URL.Path, c.binding, string(c.body))
			render := func(v any, err error) (int, []byte) {
				res, err := ok(o.success, v, err)
				if err != nil {
					res = a.fail(ctx, err)
				}
				return res.status, res.body
			}
			status, body, replayed, err := a.Core.Once(ctx, p.TenantID, o.name, key, fingerprint, o.authorize(c), render,
				func(claimed context.Context) (int, []byte) {
					c.ctx = claimed
					res, err := o.run(c)
					if err != nil {
						res = a.fail(ctx, err)
					}
					return res.status, res.body
				})
			if err != nil {
				return answer{}, err
			}
			if replayed {
				w.Header().Set("Idempotent-Replayed", "true")
			}
			return answer{status, body}, nil
		}()
		if err != nil {
			out = a.fail(ctx, err)
		}
		send(w, out)
	}
}

// gate counts the request against its caller's address and, once authenticated, its tenant.
func (a *API) gate(r *http.Request, tenant string) (core.Refusal, error) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return core.Refusal{}, err
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return core.Refusal{}, err
	}
	caller, proxy := peer, ""
	if a.trusted(peer) {
		caller, proxy = a.forwarded(r.Header.Values("X-Forwarded-For"), peer), core.AddressKey(peer)
	}
	return a.Core.Gate(r.Context(), tenant, core.AddressKey(caller), proxy)
}

func (a *API) trusted(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	return slices.ContainsFunc(a.TrustedProxies, func(p netip.Prefix) bool { return p.Contains(ip) })
}

// maxForwarded is the longest chain that is read.
const maxForwarded = 32

// forwarded is the caller a trusted peer names: the first address from the right that is not itself trusted. A
// chain that is missing, too long, trusted throughout or broken before that address is reached names nobody, and
// the peer is the caller. No other forwarding header is read.
func (a *API) forwarded(lines []string, peer netip.Addr) netip.Addr {
	chain := strings.Split(strings.Join(lines, ","), ",")
	if len(chain) > maxForwarded {
		return peer
	}
	for _, entry := range slices.Backward(chain) {
		ip, err := netip.ParseAddr(strings.Trim(entry, " \t"))
		if err != nil || ip.Zone() != "" {
			return peer
		}
		if !a.trusted(ip) {
			return ip
		}
	}
	return peer
}

// open wraps a route that needs no key: only the caller address limit applies.
func (a *API) open(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		refusal, err := a.gate(r, "")
		if err == nil {
			err = refusal.Err()
		}
		if err != nil {
			send(w, a.fail(r.Context(), err))
			return
		}
		next(w, r)
	}
}

// Handler routes every operation this build knows about.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	s := a.Core
	mux.Handle("POST /v1/verifications", a.handle(op{name: "startVerification", success: 201, limited: true, scope: "verifications:write", authorize: scopeOnly,
		run: func(c call) (answer, error) {
			req, err := decode[core.StartRequest](c.body)
			if err != nil {
				return answer{}, err
			}
			v, err := s.Start(c.ctx, c.p, req)
			return ok(201, v, err)
		}}))
	mux.Handle("POST /v1/verifications/{verification_id}/code", a.handle(op{name: "sendCode", success: 200, limited: true, scope: "verifications:write",
		binding: true, authorize: func(c call) core.Authorize { return s.MayUse(c.p, c.id, c.binding) }, run: func(c call) (answer, error) {
			req, err := decode[core.SendRequest](c.body)
			if err != nil {
				return answer{}, err
			}
			v, err := s.Send(c.ctx, c.p, c.id, c.binding, req)
			return ok(200, v, err)
		}}))
	mux.Handle("POST /v1/verifications/{verification_id}/otp", a.handle(op{name: "submitOtp", success: 200, limited: true, scope: "verifications:write",
		binding: true, authorize: func(c call) core.Authorize { return s.MayUse(c.p, c.id, c.binding) }, run: func(c call) (answer, error) {
			req, err := decode[core.SubmitRequest](c.body)
			if err != nil {
				return answer{}, err
			}
			v, err := s.Submit(c.ctx, c.p, c.id, c.binding, req)
			return ok(200, v, err)
		}}))
	mux.Handle("GET /v1/verifications/{verification_id}", a.handle(op{scope: "verifications:read", binding: true,
		run: func(c call) (answer, error) {
			v, err := s.Get(c.ctx, c.p, c.id, c.binding)
			return ok(200, v, err)
		}}))
	mux.Handle("GET /v1/verifications/{verification_id}/result", a.handle(op{scope: "results:read",
		run: func(c call) (answer, error) {
			v, err := s.Result(c.ctx, c.p, c.id)
			return ok(200, v, err)
		}}))
	mux.Handle("POST /v1/verifications/{verification_id}/evidence", a.handle(op{name: "issueEvidence", success: 201, scope: "evidence:issue",
		authorize: func(c call) core.Authorize { return s.MayIssue(c.p, c.id) }, run: func(c call) (answer, error) {
			req, err := decode[core.IssueRequest](c.body)
			if err != nil {
				return answer{}, err
			}
			v, err := s.Issue(c.ctx, c.p, c.id, req)
			return ok(201, v, err)
		}}))
	// no idempotency: replaying a stored "valid: true" would defeat single use
	mux.Handle("POST /v1/evidence/verify", a.handle(op{scope: "evidence:verify", run: func(c call) (answer, error) {
		req, err := verifyBody(c.body)
		if err != nil {
			return answer{}, err
		}
		v, err := s.Verify(c.ctx, c.p, req)
		return ok(200, v, err)
	}}))
	mux.Handle("POST /v1/sim-swap/check", a.handle(op{name: "checkSimSwap", success: 200, limited: true, scope: "sim_swap:check", authorize: scopeOnly,
		run: func(c call) (answer, error) {
			req, err := decode[core.SimSwapRequest](c.body)
			if err != nil {
				return answer{}, err
			}
			v, err := s.CheckSimSwap(c.ctx, c.p, req)
			return ok(200, v, err)
		}}))
	mux.HandleFunc("GET /.well-known/telcoguard/jwks.json", a.open(func(w http.ResponseWriter, r *http.Request) {
		doc, err := s.PublishedKeys(r.Context())
		var b []byte
		if err == nil {
			b, err = json.Marshal(doc)
		}
		if err != nil {
			send(w, a.fail(r.Context(), err))
			return
		}
		w.Header().Set("Content-Type", "application/jwk-set+json")
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Write(b)
	}))
	a.operatorRoutes(mux)
	a.demoRoutes(mux)
	mux.HandleFunc("POST /v1/provider-callbacks/{adapter_id}", a.open(a.callback))
	mux.HandleFunc("/", a.open(func(w http.ResponseWriter, r *http.Request) {
		send(w, a.fail(r.Context(), core.Fail(404, "not_found")))
	}))
	return a.middleware(mux)
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(s int) {
	r.status = s
	r.ResponseWriter.WriteHeader(s)
}

// middleware adds no-store and logs an allow-list of fields: never a body, a query, a header or a full path.
func (a *API) middleware(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := "req_" + core.NewRequestID()
		rec := &recorder{ResponseWriter: w, status: 200}
		rec.Header().Set("Cache-Control", "no-store")
		r = r.WithContext(context.WithValue(r.Context(), requestID{}, id))
		defer func() {
			if p := recover(); p != nil {
				a.Log.Error("panic", "request_id", id)
				send(rec, a.fail(r.Context(), errors.New("panic")))
			}
			_, route := mux.Handler(r)
			a.Log.Info("request", "request_id", id, "method", r.Method, "route", route, "status", rec.status,
				"ms", time.Since(start).Milliseconds())
		}()
		mux.ServeHTTP(rec, r)
	})
}

// callback hands a provider's request, headers and body as they came, to the adapter that can authenticate it.
// The query string is neither read nor logged.
func (a *API) callback(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var headers []provider.Header
	for name, values := range r.Header {
		for _, v := range values {
			headers = append(headers, provider.Header{Name: name, Value: v})
		}
	}
	switch {
	case err != nil: // too large or cut off: nothing in it is authentic
		err = core.Fail(401, "unauthorized")
	default:
		err = a.Core.Callback(r.Context(), r.PathValue("adapter_id"), headers, body)
	}
	if err != nil {
		send(w, a.fail(r.Context(), err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
