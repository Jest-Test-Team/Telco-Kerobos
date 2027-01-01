package adapter

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// instant answers every call at once.
type instant struct{}

func (instant) ID() string          { return "mock-instant" }
func (instant) Environment() string { return "mock" }
func (instant) Send(context.Context, provider.SendOp) provider.SendOutcome {
	return provider.Accepted
}
func (instant) CheckSimSwap(context.Context, provider.SimSwapOp) provider.SimSwapResult {
	return provider.SimSwapResult{State: "not_detected", ObservedAt: time.Now()}
}

// idle waits until every slot is free again: a call gives its slot back after it has answered.
func idle(s *Server, capability string) {
	for {
		s.mu.Lock()
		held := s.busy[capability]
		s.mu.Unlock()
		if held == 0 {
			return
		}
	}
}

// An answer that the provider gave in time is never reported as none: not an accepted send as ambiguous, and not a
// signal as timed out. Before the fix about one call in ten thousand was.
func TestNoAnswerIsLost(t *testing.T) {
	s := &Server{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Backend: Backend{SMS: instant{}, SimSwap: instant{}},
		Descriptor: wire.Descriptor{Capabilities: []string{wire.CapSMS, wire.CapSimSwap}, MaxDeadlineMS: 5000}}
	h := s.Handler()
	deadline := func() string { return time.Now().Add(5 * time.Second).Format(time.RFC3339Nano) }
	for _, c := range []struct{ path, capability, fields, answer string }{
		{wire.PathSend, wire.CapSMS, `"channel":"sms"`, `"outcome":"accepted"`},
		{wire.PathSimSwap, wire.CapSimSwap, `"window_hours":24`, `"state":"not_detected"`},
	} {
		const calls = 200_000
		for n := range calls {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(
				`{"protocol":1,"operation_id":"op",`+c.fields+`,"deadline":"`+deadline()+`"}`)))
			if !strings.Contains(w.Body.String(), c.answer) {
				t.Fatalf("%s, call %d of %d: %d %s", c.path, n, calls, w.Code, w.Body)
			}
			idle(s, c.capability)
		}
	}
}

func TestAReadyAnswerIsTakenAfterTheDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 1000 {
		done, v := make(chan *int, 1), 7
		done <- &v
		if got := awaited(ctx, done); got == nil || *got != 7 {
			t.Fatal("an answer that was there was not taken")
		}
	}
	if awaited(ctx, make(chan *int, 1)) != nil {
		t.Fatal("an answer from nowhere")
	}
}

// A call that does not answer ends at the deadline without one, and keeps its slot until it has really ended.
func TestACallThatNeverAnswersKeepsItsSlot(t *testing.T) {
	s := &Server{Descriptor: wire.Descriptor{Capabilities: []string{wire.CapSMS}, MaxDeadlineMS: 5000}}
	end := make(chan struct{})
	_, refused, ok := run(s, context.Background(), wire.CapSMS, time.Now().Add(50*time.Millisecond),
		func(context.Context) int { <-end; return 1 })
	if ok || refused != "" {
		t.Fatal(ok, refused)
	}
	s.mu.Lock()
	held := s.busy[wire.CapSMS]
	s.mu.Unlock()
	if held != 1 {
		t.Fatal("slots held while the call runs:", held)
	}
	close(end)
	for wait := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		s.mu.Lock()
		held = s.busy[wire.CapSMS]
		s.mu.Unlock()
		if held == 0 {
			return
		}
		if time.Now().After(wait) {
			t.Fatal("the slot was not given back")
		}
	}
}
