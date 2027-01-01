package adapter_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/certs"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// rogue is an adapter with good certificates that answers as it likes.
func rogue(t *testing.T, answer http.HandlerFunc) *adapter.Client {
	t.Helper()
	dir, now := t.TempDir(), time.Now()
	if err := certs.Make(dir, []string{"mock-sms"}, now); err != nil {
		t.Fatal(err)
	}
	server, err := certs.Server(filepath.Join(dir, "mock-sms"), "mock-sms", now)
	if err != nil {
		t.Fatal(err)
	}
	client, err := certs.Client(filepath.Join(dir, certs.Core), "mock-sms", now)
	if err != nil {
		t.Fatal(err)
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", server)
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: answer, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close() })
	return &adapter.Client{Name: "mock-sms", URL: "https://" + l.Addr().String(), TLS: client}
}

// Whatever comes back once the request has left, short of a well-formed reply, leaves the send ambiguous and a
// signal unavailable. Nothing is asked twice.
func TestBadReplies(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000001"
	good := `{"protocol":1,"operation_id":"` + id + `","outcome":"not_sent"`
	say := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, answer := range map[string]http.HandlerFunc{
		"garbage":           say(200, "not_sent"),
		"empty":             say(200, ""),
		"an error status":   say(500, good+"}"),
		"a refusal status":  say(400, good+"}"),
		"another protocol":  say(200, strings.Replace(good, `:1,`, `:2,`, 1)+"}"),
		"another operation": say(200, strings.Replace(good, id, "x", 1)+"}"),
		"unknown outcome":   say(200, strings.Replace(good, "not_sent", "maybe", 1)+"}"),
		"unknown member":    say(200, good+`,"source":"live"}`),
		"a member twice":    say(200, good+`,"outcome":"accepted"}`),
		"a second reply":    say(200, good+"}"+good+"}"),
		"oversized":         say(200, good+`,"reason":"`+strings.Repeat("x", 70_000)+`"}`),
		"cut off":           say(200, good[:20]),
		"a redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		},
		"hung up": func(w http.ResponseWriter, _ *http.Request) {
			c, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = c.(*tls.Conn).NetConn().(*net.TCPConn).SetLinger(0)
				_ = c.Close()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			c := rogue(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				answer(w, r)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			outcome, result := c.SendResult(ctx, provider.SendOp{OperationID: id, Channel: "sms"})
			if outcome != provider.Ambiguous || !result.Fault {
				t.Error("send:", outcome, result)
			}
			if got := c.CheckSimSwap(ctx, provider.SimSwapOp{}); got.State != "unavailable" || got.Source != "mock-sms" ||
				got.Environment != "mock" {
				t.Errorf("signal: %+v", got)
			}
			if n := requests.Load(); n != 2 {
				t.Error("requests", n)
			}
		})
	}
}

// The core bounds what an adapter reports, whatever the adapter's own parser does.
func TestReportsAreBounded(t *testing.T) {
	report := func(id string) string {
		return `{"event_id":"` + id + `","tenant":"t","operation_id":"o","outcome":"accepted"}`
	}
	many := func(n int) string { return strings.TrimSuffix(strings.Repeat(report("e")+",", n), ",") }
	for name, c := range map[string]struct {
		reports string
		taken   int
	}{
		"a hundred":             {many(100), 100},
		"a hundred and one":     {many(101), 0},
		"an id of 128":          {report(strings.Repeat("x", 128)), 1},
		"an id of 129":          {report(strings.Repeat("x", 129)), 0},
		"no id":                 {report(""), 0},
		"a zero byte in the id": {report(`a\u0000`), 0},
	} {
		client := rogue(t, func(w http.ResponseWriter, r *http.Request) {
			var q struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&q)
			_, _ = io.WriteString(w, `{"protocol":1,"operation_id":"`+q.OperationID+`","reports":[`+c.reports+`]}`)
		})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		got, err := client.Reports(ctx, nil, []byte("x"))
		cancel()
		if len(got) != c.taken || (err == nil) != (c.taken > 0) {
			t.Error(name, len(got), err)
		}
	}
}
