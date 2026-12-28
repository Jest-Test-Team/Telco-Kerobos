// Package adaptertest is the suite every adapter of the registry runs: the protocol, its refusals, and what the
// core may conclude from each way a call can end. It is for tests only.
package adaptertest

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/certs"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// How the stubbed provider's next call goes.
const (
	Success   = "success"
	Rejection = "rejection"
	Ambiguous = "ambiguous"
	Throttled = "throttled"
	Panic     = "panic"
	Slow      = "slow" // does not return before Release
)

// Provider is the stubbed provider behind an adapter.
type Provider interface {
	Next(how string)
	Release()
	Calls() int
}

// Dialer is the only way an adapter's backend may reach a provider.
type Dialer func(ctx context.Context, network, address string) (net.Conn, error)

// Entry is one adapter of the registry with its provider stubbed.
type Entry struct {
	ID  string
	New func(t *testing.T, dial Dialer) (adapter.Backend, wire.Descriptor, Provider)
}

// LoopbackOnly fails the test on a connection to anywhere else.
func LoopbackOnly(t *testing.T) Dialer {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if a, err := netip.ParseAddrPort(address); err != nil || !a.Addr().Unmap().IsLoopback() {
			t.Errorf("an adapter dialled %s", address)
			return nil, fmt.Errorf("%s is not loopback", address)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, address)
	}
}

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// Running is one adapter served on loopback inside the test.
type Running struct {
	Client *adapter.Client
	Server *http.Server
	Certs  string
	log    buffer
}

// Start serves an adapter and gives the core's client for it.
func Start(t *testing.T, backend adapter.Backend, d wire.Descriptor) *Running {
	t.Helper()
	r := &Running{Certs: t.TempDir()}
	now := time.Now()
	if err := certs.Make(r.Certs, []string{d.ID}, now); err != nil {
		t.Fatal(err)
	}
	server, err := certs.Server(filepath.Join(r.Certs, d.ID), d.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	client, err := certs.Client(filepath.Join(r.Certs, certs.Core), d.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &adapter.Server{Descriptor: d, Backend: backend, Log: slog.New(slog.NewJSONHandler(&r.log, nil))}
	r.Server = s.HTTP(server)
	go func() { _ = r.Server.ServeTLS(l, "", "") }()
	t.Cleanup(func() { _ = r.Server.Close() })
	r.Client = &adapter.Client{Name: d.ID, URL: "https://" + l.Addr().String(), TLS: client, Dial: LoopbackOnly(t)}
	return r
}

const (
	number        = "+447700900001"
	code          = "824613"
	authorization = "mock-network-authorization"
)

// kind is one capability seen from the client.
type kind struct {
	capability string
	// call makes one call and says how it ended: the outcome or state, and what the router is told
	call func(context.Context, *adapter.Client) (string, adapter.Result)
}

var operations struct {
	sync.Mutex
	n int
}

func operation() string {
	operations.Lock()
	defer operations.Unlock()
	operations.n++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", operations.n)
}

func send(channel string) func(context.Context, *adapter.Client) (string, adapter.Result) {
	return func(ctx context.Context, c *adapter.Client) (string, adapter.Result) {
		o, r := c.SendResult(ctx, provider.SendOp{Target: provider.Target{Tenant: "demo-a", VerificationID: "tg_v_1",
			Number: number}, OperationID: operation(), Channel: channel, Code: code, Locale: "en"})
		return string(o), r
	}
}

var kinds = []kind{
	{wire.CapSMS, send("sms")},
	{wire.CapVoice, send("voice")},
	{wire.CapSimSwap, func(ctx context.Context, c *adapter.Client) (string, adapter.Result) {
		o, r := c.SimSwapResult(ctx, provider.SimSwapOp{Target: provider.Target{Number: number}, WindowHours: 240})
		return o.State, r
	}},
	{wire.CapNetwork, func(ctx context.Context, c *adapter.Client) (string, adapter.Result) {
		o, r := c.NetworkResult(ctx, provider.NetworkOp{Target: provider.Target{Number: number},
			Authorization: authorization})
		return o.Result, r
	}},
}

func isSend(capability string) bool { return capability == wire.CapSMS || capability == wire.CapVoice }

func within(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// Run is the suite.
func Run(t *testing.T, e Entry) {
	start := func(t *testing.T) (*Running, wire.Descriptor, Provider) {
		t.Helper()
		b, d, p := e.New(t, LoopbackOnly(t))
		return Start(t, b, d), d, p
	}

	t.Run("descriptor", func(t *testing.T) {
		r, d, _ := start(t)
		got, err := r.Client.Describe(within(t, time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != e.ID || got.Environment != "mock" || !slices.Equal(got.Capabilities, d.Capabilities) {
			t.Errorf("%+v", got)
		}
		other := *r.Client
		other.Name = "mock-somebody"
		if _, err := other.Describe(within(t, time.Second)); err == nil {
			t.Error("accepted as another adapter")
		}
	})

	_, declared, _ := e.New(t, LoopbackOnly(t))
	for _, k := range kinds {
		if !slices.Contains(declared.Capabilities, k.capability) {
			t.Run("undeclared "+k.capability, func(t *testing.T) {
				r, _, p := start(t)
				got, how := k.call(within(t, time.Second), r.Client)
				if isSend(k.capability) && (got != "not_sent" || how.Reason != wire.ReasonUnsupported) ||
					!isSend(k.capability) && got != "unavailable" || p.Calls() != 0 {
					t.Error(got, how, p.Calls())
				}
			})
			continue
		}
		t.Run(k.capability, func(t *testing.T) { capability(t, start, k) })
	}

	t.Run("refused requests", func(t *testing.T) {
		r, _, p := start(t)
		tlsConfig := r.Client.TLS.Clone()
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsConfig}}
		post := func(path, body string) int {
			res, err := client.Post(r.Client.URL+path, "application/json", strings.NewReader(body))
			if err != nil {
				return 0
			}
			defer res.Body.Close()
			return res.StatusCode
		}
		at := time.Now().Add(time.Minute).Format(time.RFC3339Nano)
		body := func(protocol int, more string) string {
			return fmt.Sprintf(`{"protocol":%d,"operation_id":"o","channel":"sms","number":"%s","code":"%s",
				"deadline":"%s"%s}`, protocol, number, code, at, more)
		}
		for name, c := range map[string]struct {
			body string
			want int
		}{
			"another protocol":     {body(2, ""), 400},
			"an unknown member":    {body(1, `,"priority":1`), 400},
			"a member twice":       {body(1, `,"code":"000000"`), 400},
			"a name in other case": {body(1, `,"Code":"000000"`), 400},
			"two messages":         {body(1, "") + body(1, ""), 400},
			"oversized":            {body(1, `,"script":"`+strings.Repeat("x", wire.MaxBody)+`"`), 413},
			"no deadline":          {`{"protocol":1,"operation_id":"o","channel":"sms"}`, 400},
		} {
			if got := post(wire.PathSend, c.body); got != c.want {
				t.Error(name, got)
			}
		}
		// a client of its own: the first one may still be dialling a spare connection with the certificate
		bare := r.Client.TLS.Clone()
		bare.Certificates, bare.GetClientCertificate = nil, nil
		client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: bare}}
		if got := post(wire.PathSend, body(1, "")); got != 0 {
			t.Error("without a certificate", got)
		}
		if p.Calls() != 0 {
			t.Error("a refused request reached the provider", p.Calls())
		}
	})

	t.Run("nothing secret in the log", func(t *testing.T) {
		r, _, p := start(t)
		for _, k := range kinds {
			for _, how := range []string{Success, Ambiguous, Panic} {
				p.Next(how)
				k.call(within(t, time.Second), r.Client)
			}
		}
		log := r.log.String()
		for _, secret := range []string{number, number[1:], code, authorization} {
			if strings.Contains(log, secret) {
				t.Errorf("the log holds %q:\n%s", secret, log)
			}
		}
		if !strings.Contains(log, "operation_id") {
			t.Error("nothing was logged, so nothing was checked")
		}
	})
}

// capability is what every declared capability must do.
func capability(t *testing.T, start func(*testing.T) (*Running, wire.Descriptor, Provider), k kind) {
	sends := isSend(k.capability)
	// what a call that may have reached the provider comes to, and one that certainly did not
	lost, held := "unavailable", "unavailable"
	if sends {
		lost, held = "ambiguous", "not_sent"
	}

	t.Run("outcomes", func(t *testing.T) {
		r, _, p := start(t)
		type want struct {
			got   string
			fault bool
		}
		cases := map[string]want{Success: {"accepted", false}, Rejection: {"rejected", false},
			Ambiguous: {"ambiguous", true}, Throttled: {"not_sent", true}, Panic: {"ambiguous", true}}
		if !sends {
			ok := map[string]string{wire.CapSimSwap: "not_detected", wire.CapNetwork: "confirmed"}[k.capability]
			cases = map[string]want{Success: {ok, false}, Ambiguous: {"unavailable", true},
				Throttled: {"unavailable", true}, Panic: {"unavailable", true}}
		}
		for how, w := range cases {
			before := p.Calls()
			p.Next(how)
			got, result := k.call(within(t, 2*time.Second), r.Client)
			if got != w.got || result.Fault != w.fault || p.Calls() != before+1 {
				t.Error(how, got, result, p.Calls()-before)
			}
		}
	})

	t.Run("deadline", func(t *testing.T) {
		r, _, p := start(t)
		t.Cleanup(p.Release)
		p.Next(Slow)
		from := time.Now()
		got, result := k.call(within(t, 300*time.Millisecond), r.Client)
		if got != lost || !result.Fault || time.Since(from) > 2*time.Second {
			t.Error(got, result, time.Since(from))
		}
	})

	t.Run("nothing is written after the deadline", func(t *testing.T) {
		r, _, p := start(t)
		past, cancel := context.WithDeadline(context.WithoutCancel(t.Context()), time.Now())
		defer cancel()
		if got, _ := k.call(past, r.Client); got != held {
			t.Error("already passed:", got)
		}
		// the process pauses between connecting and writing
		ctx := within(t, 5*time.Second)
		var connected bool
		c := *r.Client
		c.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			connected = true
			return LoopbackOnly(t)(ctx, network, address)
		}
		c.Now = func() time.Time {
			if connected {
				return time.Now().Add(time.Minute)
			}
			return time.Now()
		}
		if got, _ := k.call(ctx, &c); got != held || !connected {
			t.Error("paused:", got, connected)
		}
		if p.Calls() != 0 {
			t.Error("the provider was called", p.Calls())
		}
	})

	t.Run("cap", func(t *testing.T) {
		r, _, p := start(t)
		t.Cleanup(p.Release)
		var wg sync.WaitGroup
		for range adapter.Slots {
			p.Next(Slow)
		}
		for range adapter.Slots {
			wg.Go(func() { k.call(within(t, 10*time.Second), r.Client) })
		}
		for until := time.Now().Add(5 * time.Second); p.Calls() < adapter.Slots; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatal("the calls did not arrive", p.Calls())
			}
		}
		from := time.Now()
		got, result := k.call(within(t, 5*time.Second), r.Client)
		if got != held || result.Fault || result.Reason != wire.ReasonBusy || time.Since(from) > 2*time.Second ||
			p.Calls() != adapter.Slots {
			t.Error(got, result, time.Since(from), p.Calls())
		}
		p.Release()
		wg.Wait()
		if got, _ := k.call(within(t, time.Second), r.Client); got == held {
			t.Error("the slots were not given back")
		}
	})

	t.Run("adapter gone", func(t *testing.T) {
		r, _, p := start(t)
		t.Cleanup(p.Release)
		p.Next(Slow)
		go func() {
			for p.Calls() == 0 {
				time.Sleep(5 * time.Millisecond)
			}
			_ = r.Server.Close()
		}()
		if got, result := k.call(within(t, 5*time.Second), r.Client); got != lost || !result.Fault {
			t.Error("during the call:", got, result)
		}
		if got, result := k.call(within(t, time.Second), r.Client); got != held || !result.Fault {
			t.Error("afterwards:", got, result)
		}
	})

	t.Run("an adapter that is not trusted", func(t *testing.T) {
		r, _, p := start(t)
		c := *r.Client
		c.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: c.TLS.Certificates}
		if got, result := k.call(within(t, time.Second), &c); got != held || !result.Fault || p.Calls() != 0 {
			t.Error(got, result, p.Calls())
		}
	})
}
