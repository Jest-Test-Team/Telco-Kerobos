package adapter

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// Client is the core's side of one adapter. It is a provider.CodeSender, SimSwapChecker and NetworkVerifier.
// Who answers is the configuration's ID and the certificate's name; no reply can say so for itself.
type Client struct {
	Name string // the adapter's id in the configuration
	URL  string // https://127.0.0.1:<port>
	TLS  *tls.Config
	Now  func() time.Time // nil: time.Now

	// Dial is for tests; nil dials the network.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)

	// Known keeps the last description the adapter gave; nil: none is kept.
	Known *atomic.Pointer[wire.Descriptor]
}

// Serves is false only when the adapter has said that it does not have the capability or serve the country.
func (c *Client) Serves(capability, country string) bool {
	if c.Known == nil || c.Known.Load() == nil {
		return true
	}
	d := c.Known.Load()
	return slices.Contains(d.Capabilities, capability) &&
		(slices.Contains(d.Countries, "*") || slices.Contains(d.Countries, country))
}

// defaultTime is the deadline of a call whose context has none.
const defaultTime = 5 * time.Second

func (c *Client) ID() string          { return c.Name }
func (c *Client) Environment() string { return "mock" }

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// passed is checked on the monotonic and on the wall clock: either may have run on without the other.
func (c *Client) passed(deadline time.Time) bool {
	now := c.now()
	return !now.Before(deadline) || !now.Round(0).Before(deadline.Round(0))
}

var errLate = errors.New("the deadline passed before the request was written")

// guarded is a request body that looks at the deadline again when it is about to be written. The number and the
// code are in the body, so a request whose body never left was not carried out.
type guarded struct {
	r    io.Reader
	late func() bool
	sent bool
	// refused is set when the body was held back
	refused atomic.Bool
}

func (g *guarded) Read(p []byte) (int, error) {
	if !g.sent {
		if g.late() {
			g.refused.Store(true)
			return 0, errLate
		}
		g.sent = true
	}
	return g.r.Read(p)
}

// failure says how a call without a usable reply ended. written false means that the adapter cannot have acted.
type failure struct {
	written bool
	timeout bool
}

// exchange makes one call on a connection of its own, without redirects, proxy or retry.
func (c *Client) exchange(ctx context.Context, method, path string, deadline time.Time, message, into any) *failure {
	var body []byte
	if message != nil {
		var err error
		if body, err = json.Marshal(message); err != nil {
			return &failure{}
		}
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, nil)
	if err != nil || req.URL.Scheme != "https" {
		return &failure{}
	}
	g := &guarded{r: bytes.NewReader(body), late: func() bool { return c.passed(deadline) }}
	if message != nil {
		req.Body, req.ContentLength = io.NopCloser(g), int64(len(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if c.passed(deadline) {
		return &failure{timeout: true}
	}
	transport := &http.Transport{TLSClientConfig: c.TLS.Clone(), DisableKeepAlives: true, DisableCompression: true,
		DialContext: c.Dial}
	defer transport.CloseIdleConnections()
	res, err := transport.RoundTrip(req)
	if err != nil {
		// TLS 1.3 lets a server refuse our certificate after the request left: that counts as written
		return &failure{written: connected.Load() && !g.refused.Load(),
			timeout: g.refused.Load() || errors.Is(ctx.Err(), context.DeadlineExceeded)}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || wire.Decode(res.Body, into) != nil {
		return &failure{written: true, timeout: errors.Is(ctx.Err(), context.DeadlineExceeded)}
	}
	return nil
}

func deadlineOf(ctx context.Context) time.Time {
	if d, ok := ctx.Deadline(); ok {
		return d
	}
	return time.Now().Add(defaultTime)
}

// Describe asks the adapter what it is, and refuses one that is not the configured, simulated adapter.
func (c *Client) Describe(ctx context.Context) (wire.Descriptor, error) {
	var d wire.Descriptor
	if f := c.exchange(ctx, http.MethodGet, wire.PathDescriptor, deadlineOf(ctx), nil, &d); f != nil {
		return d, errors.New("adapter " + c.Name + " does not answer")
	}
	if d.Protocol != wire.Protocol || d.ID != c.Name || d.Environment != "mock" || d.MaxDeadlineMS <= 0 {
		return wire.Descriptor{}, errors.New("adapter " + c.Name + " answers as something else")
	}
	if c.Known != nil {
		c.Known.Store(&d)
	}
	return d, nil
}

// Result is how one call ended for whoever decides about failover and circuits. Fault: it counts against the
// adapter. A refusal for load, a cancelled call and a rejected send do not.
type Result struct {
	Fault  bool
	Reason string
}

// SendResult makes the send call. The outcome is not_sent only when no byte of the request left or the adapter
// said so in a well-formed reply; every other failure is ambiguous.
func (c *Client) SendResult(ctx context.Context, op provider.SendOp) (provider.SendOutcome, Result) {
	deadline := deadlineOf(ctx)
	var r wire.SendReply
	f := c.exchange(ctx, http.MethodPost, wire.PathSend, deadline, wire.Send{Protocol: wire.Protocol,
		OperationID: op.OperationID, Attempt: op.Attempt, Tenant: op.Tenant, VerificationID: op.VerificationID, Channel: op.Channel,
		Number: op.Number, Code: op.Code, Locale: op.Locale, Script: op.Script, Deadline: deadline.Round(0)}, &r)
	cancelled := errors.Is(ctx.Err(), context.Canceled)
	if f != nil {
		if f.written {
			return provider.Ambiguous, Result{Fault: !cancelled}
		}
		return provider.NotSent, Result{Fault: !cancelled}
	}
	outcome := provider.SendOutcome(r.Outcome)
	switch {
	case r.Protocol != wire.Protocol || r.OperationID != op.OperationID:
	case outcome == provider.Accepted || outcome == provider.Rejected:
		return outcome, Result{}
	case outcome == provider.NotSent:
		return outcome, Result{Fault: r.Reason != wire.ReasonBusy, Reason: r.Reason}
	}
	return provider.Ambiguous, Result{Fault: true}
}

func (c *Client) Send(ctx context.Context, op provider.SendOp) provider.SendOutcome {
	outcome, _ := c.SendResult(ctx, op)
	return outcome
}

// signalReasons are the reasons of the contract that an adapter may give.
var signalReasons = []string{"", "no_network_authorization", "unsupported_connection", "not_applicable", "timeout",
	"provider_error", "insufficient_history", "window_not_supported"}

// observe makes a signal call. Anything wrong with it is "unavailable".
func (c *Client) observe(ctx context.Context, path, operation string, deadline time.Time, message any,
	states []string) (wire.Observation, Result) {
	unavailable := func(reason string) wire.Observation { return wire.Observation{State: "unavailable", Reason: reason} }
	var r wire.Observation
	if f := c.exchange(ctx, http.MethodPost, path, deadline, message, &r); f != nil {
		reason := "provider_error"
		if f.timeout {
			reason = "timeout"
		}
		return unavailable(reason), Result{Fault: !errors.Is(ctx.Err(), context.Canceled)}
	}
	if r.Protocol != wire.Protocol || r.OperationID != operation || !slices.Contains(states, r.State) {
		return unavailable("provider_error"), Result{Fault: true}
	}
	switch r.Reason {
	case wire.ReasonBusy:
		return unavailable("provider_error"), Result{Reason: r.Reason}
	case wire.ReasonDeadline:
		return unavailable("timeout"), Result{Fault: true, Reason: r.Reason}
	}
	if !slices.Contains(signalReasons, r.Reason) {
		return unavailable("provider_error"), Result{Fault: true}
	}
	return r, Result{Fault: r.State == "unavailable" && (r.Reason == "timeout" || r.Reason == "provider_error")}
}

func when(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// SimSwapResult makes the SIM swap call.
func (c *Client) SimSwapResult(ctx context.Context, op provider.SimSwapOp) (provider.SimSwapResult, Result) {
	deadline, id := deadlineOf(ctx), rand.Text()
	r, how := c.observe(ctx, wire.PathSimSwap, id, deadline, wire.SimSwap{Protocol: wire.Protocol, OperationID: id,
		Number: op.Number, WindowHours: op.WindowHours, Script: op.Script, Deadline: deadline.Round(0)},
		[]string{"detected", "not_detected", "unavailable"})
	return provider.SimSwapResult{State: r.State, Reason: r.Reason, Source: c.Name, Environment: "mock",
		ObservedAt: when(r.ObservedAt), SwappedAt: r.SwappedAt}, how
}

func (c *Client) CheckSimSwap(ctx context.Context, op provider.SimSwapOp) provider.SimSwapResult {
	r, _ := c.SimSwapResult(ctx, op)
	return r
}

// NetworkResult makes the number verification call.
func (c *Client) NetworkResult(ctx context.Context, op provider.NetworkOp) (provider.NetworkResult, Result) {
	deadline, id := deadlineOf(ctx), rand.Text()
	r, how := c.observe(ctx, wire.PathNumber, id, deadline, wire.Number{Protocol: wire.Protocol, OperationID: id,
		Number: op.Number, Authorization: op.Authorization, Script: op.Script, Deadline: deadline.Round(0)},
		[]string{"confirmed", "not_confirmed", "not_checked", "unavailable"})
	return provider.NetworkResult{Result: r.State, Reason: r.Reason, Source: c.Name, Environment: "mock",
		ObservedAt: when(r.ObservedAt)}, how
}

func (c *Client) VerifyNumber(ctx context.Context, op provider.NetworkOp) provider.NetworkResult {
	r, _ := c.NetworkResult(ctx, op)
	return r
}

var (
	// ErrRefused is a callback that its adapter did not find authentic.
	ErrRefused = errors.New("callback refused")
	// ErrBusy is an adapter with every callback slot taken.
	ErrBusy = errors.New("adapter busy")
)

const (
	maxReports = 100
	maxEventID = 128
)

// Reports asks the adapter to authenticate and read a callback.
func (c *Client) Reports(ctx context.Context, headers []provider.Header, body []byte) ([]provider.Report, error) {
	deadline, id := deadlineOf(ctx), rand.Text()
	q := wire.Callback{Protocol: wire.Protocol, OperationID: id, Body: body, Deadline: deadline.Round(0),
		Headers: []wire.Header{}}
	for _, h := range headers {
		q.Headers = append(q.Headers, wire.Header{Name: h.Name, Value: h.Value})
	}
	var r wire.CallbackReply
	if f := c.exchange(ctx, http.MethodPost, wire.PathCallbacks, deadline, q, &r); f != nil {
		return nil, errors.New("adapter " + c.Name + " does not answer")
	}
	switch {
	case r.Protocol != wire.Protocol || r.OperationID != id:
		return nil, errors.New("adapter " + c.Name + " answers as something else")
	case r.Reason == wire.ReasonBusy:
		return nil, ErrBusy
	case r.Refused:
		return nil, ErrRefused
	}
	// the core's own limits: it does not rely on the adapter's parser for them
	if len(r.Reports) > maxReports {
		return nil, errors.New("adapter " + c.Name + " reports too much at once")
	}
	var out []provider.Report
	for _, x := range r.Reports {
		if x.EventID == "" || len(x.EventID) > maxEventID || strings.ContainsRune(x.EventID+x.Tenant, 0) {
			return nil, errors.New("adapter " + c.Name + " reports an unusable event id or tenant")
		}
		o := provider.SendOutcome(x.Outcome)
		if o != provider.Accepted && o != provider.Rejected {
			return nil, errors.New("adapter " + c.Name + " reports an unknown outcome")
		}
		out = append(out, provider.Report{EventID: x.EventID, Tenant: x.Tenant, OperationID: x.OperationID, Outcome: o})
	}
	return out, nil
}
