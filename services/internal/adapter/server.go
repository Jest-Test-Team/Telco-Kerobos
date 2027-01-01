// Package adapter is both ends of the protocol between the core and an adapter: the server an adapter process
// runs, and the core's client.
package adapter

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// Backend is what an adapter drives. A field is nil when the adapter does not have the capability.
type Backend struct {
	Network provider.NetworkVerifier
	SimSwap provider.SimSwapChecker
	SMS     provider.CodeSender
	Voice   provider.CodeSender
	Reports provider.ReportParser
}

// Slots is how many calls of one capability an adapter carries at once. There is no queue.
const Slots = 20

// Server serves one adapter.
type Server struct {
	Descriptor wire.Descriptor
	Backend    Backend
	Log        *slog.Logger

	mu   sync.Mutex
	busy map[string]int
}

// HTTP is the server to listen with: mutual TLS, and nothing of a request in its logs.
func (s *Server) HTTP(tlsConfig *tls.Config) *http.Server {
	return &http.Server{Handler: s.Handler(), TLSConfig: tlsConfig, ReadTimeout: 10 * time.Second,
		WriteTimeout: 20 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10,
		ErrorLog: log.New(io.Discard, "", 0)}
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET "+wire.PathDescriptor, func(w http.ResponseWriter, _ *http.Request) { reply(w, s.Descriptor) })
	m.HandleFunc("POST "+wire.PathSend, s.send)
	m.HandleFunc("POST "+wire.PathSimSwap, s.simSwap)
	m.HandleFunc("POST "+wire.PathNumber, s.number)
	m.HandleFunc("POST "+wire.PathCallbacks, s.callback)
	return m
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// read takes a request. A refused one has reached no provider.
func read(w http.ResponseWriter, r *http.Request, into any, protocol *int, operation *string, deadline *time.Time) bool {
	limit := wire.MaxBody
	if r.URL.Path == wire.PathCallbacks {
		limit = wire.MaxCallback
	}
	err := wire.DecodeUpTo(r.Body, limit, into)
	switch {
	case errors.Is(err, wire.ErrTooLarge):
		http.Error(w, "too large", http.StatusRequestEntityTooLarge)
	case err != nil || *protocol != wire.Protocol || *operation == "" || deadline.IsZero():
		http.Error(w, "bad request", http.StatusBadRequest)
	default:
		return true
	}
	return false
}

// run makes one provider call inside the capability's slots and before the deadline, and gives either the answer
// or why there is none. refused means that the provider was not called; "" with no refusal and ok false means that
// it was called and did not answer in time.
func run[T any](s *Server, ctx context.Context, capability string, deadline time.Time,
	call func(context.Context) T) (answer T, refused string, ok bool) {
	if !slices.Contains(s.Descriptor.Capabilities, capability) {
		return answer, wire.ReasonUnsupported, false
	}
	s.mu.Lock()
	if s.busy == nil {
		s.busy = map[string]int{}
	}
	if s.busy[capability] >= Slots {
		s.mu.Unlock()
		return answer, wire.ReasonBusy, false
	}
	s.busy[capability]++
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		s.busy[capability]--
		s.mu.Unlock()
	}
	pausePoint("adapter.call")
	longest := time.Duration(s.Descriptor.MaxDeadlineMS) * time.Millisecond
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(time.Until(deadline), longest))
	// Cancelled here and not by the goroutine of the call: a context cancelled along with the answer would let the
	// wait below find both and report the answer as lost. When this returns without an answer, ctx has ended.
	defer cancel()
	done := make(chan *T, 1)
	// directly before the provider call: a request that waited past its time is not carried out
	if !time.Now().Before(deadline) {
		release()
		return answer, wire.ReasonDeadline, false
	}
	go func() {
		// the slot is held until the call has really ended
		defer release()
		defer func() {
			if recover() != nil {
				s.Log.Error("provider call failed", "capability", capability)
				done <- nil
			}
		}()
		v := call(ctx)
		done <- &v
	}()
	if v := awaited(ctx, done); v != nil {
		return *v, "", true
	}
	return answer, "", false
}

// awaited waits for the call's answer until ctx ends; nil: there is none. An answer that is already there is taken
// also when ctx has ended.
func awaited[T any](ctx context.Context, done <-chan *T) *T {
	select {
	case v := <-done:
		return v
	case <-ctx.Done():
	}
	select {
	case v := <-done:
		return v
	default:
		return nil
	}
}

func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	var q wire.Send
	if !read(w, r, &q, &q.Protocol, &q.OperationID, &q.Deadline) {
		return
	}
	var capability string
	var sender provider.CodeSender
	switch q.Channel {
	case "sms":
		capability, sender = wire.CapSMS, s.Backend.SMS
	case "voice":
		capability, sender = wire.CapVoice, s.Backend.Voice
	}
	op := provider.SendOp{Target: provider.Target{Tenant: q.Tenant, VerificationID: q.VerificationID, Number: q.Number,
		Script: q.Script}, OperationID: q.OperationID, Attempt: q.Attempt, Channel: q.Channel, Code: q.Code, Locale: q.Locale}
	outcome, refused, ok := run(s, r.Context(), capability, q.Deadline, func(ctx context.Context) provider.SendOutcome {
		return sender.Send(ctx, op)
	})
	out := wire.SendReply{Protocol: wire.Protocol, OperationID: q.OperationID, Outcome: string(outcome)}
	switch {
	case refused != "":
		out.Outcome, out.Reason = string(provider.NotSent), refused
	case !ok:
		out.Outcome = string(provider.Ambiguous)
	}
	s.Log.Info("send", "operation_id", q.OperationID, "outcome", out.Outcome, "reason", out.Reason)
	reply(w, out)
}

// observation turns what run gave for a signal into the reply.
func observation(operation, refused string, ok bool, state, reason string, observed time.Time, swapped *time.Time) wire.Observation {
	out := wire.Observation{Protocol: wire.Protocol, OperationID: operation, State: state, Reason: reason, SwappedAt: swapped}
	if !observed.IsZero() {
		out.ObservedAt = &observed
	}
	switch {
	case refused != "":
		out.State, out.Reason = "unavailable", refused
	case !ok:
		out.State, out.Reason = "unavailable", "timeout"
	}
	return out
}

func (s *Server) simSwap(w http.ResponseWriter, r *http.Request) {
	var q wire.SimSwap
	if !read(w, r, &q, &q.Protocol, &q.OperationID, &q.Deadline) {
		return
	}
	op := provider.SimSwapOp{Target: provider.Target{Number: q.Number, Script: q.Script}, WindowHours: q.WindowHours}
	got, refused, ok := run(s, r.Context(), wire.CapSimSwap, q.Deadline, func(ctx context.Context) provider.SimSwapResult {
		return s.Backend.SimSwap.CheckSimSwap(ctx, op)
	})
	out := observation(q.OperationID, refused, ok, got.State, got.Reason, got.ObservedAt, got.SwappedAt)
	s.Log.Info("sim_swap", "operation_id", q.OperationID, "state", out.State, "reason", out.Reason)
	reply(w, out)
}

func (s *Server) number(w http.ResponseWriter, r *http.Request) {
	var q wire.Number
	if !read(w, r, &q, &q.Protocol, &q.OperationID, &q.Deadline) {
		return
	}
	op := provider.NetworkOp{Target: provider.Target{Number: q.Number, Script: q.Script}, Authorization: q.Authorization}
	got, refused, ok := run(s, r.Context(), wire.CapNetwork, q.Deadline, func(ctx context.Context) provider.NetworkResult {
		return s.Backend.Network.VerifyNumber(ctx, op)
	})
	out := observation(q.OperationID, refused, ok, got.Result, got.Reason, got.ObservedAt, nil)
	s.Log.Info("number", "operation_id", q.OperationID, "state", out.State, "reason", out.Reason)
	reply(w, out)
}

// callback authenticates a provider's report. It has slots of its own.
func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	var q wire.Callback
	if !read(w, r, &q, &q.Protocol, &q.OperationID, &q.Deadline) {
		return
	}
	headers := make([]provider.Header, len(q.Headers))
	for i, h := range q.Headers {
		headers[i] = provider.Header{Name: h.Name, Value: h.Value}
	}
	type parsed struct {
		reports []provider.Report
		err     error
	}
	got, refused, ok := run(s, r.Context(), wire.CapReports, q.Deadline, func(context.Context) parsed {
		reports, err := s.Backend.Reports.Parse(headers, q.Body)
		return parsed{reports, err}
	})
	out := wire.CallbackReply{Protocol: wire.Protocol, OperationID: q.OperationID}
	switch {
	case refused != "":
		out.Refused, out.Reason = true, refused
	case !ok || got.err != nil:
		out.Refused = true
	default:
		for _, x := range got.reports {
			out.Reports = append(out.Reports, wire.Report{EventID: x.EventID, Tenant: x.Tenant, OperationID: x.OperationID,
				Outcome: string(x.Outcome)})
		}
	}
	s.Log.Info("callback", "refused", out.Refused, "reason", out.Reason, "reports", len(out.Reports))
	reply(w, out)
}
