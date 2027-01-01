package adaptertest

import (
	"context"
	"sync"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// Stub makes a provider that lives inside its adapter, as the simulated ones do, go as the suite says.
type Stub struct {
	inner adapter.Backend

	mu       sync.Mutex
	next     []string
	calls    int
	released chan struct{}
}

// Wrap puts a stub in front of every capability the backend has.
func Wrap(b adapter.Backend) (adapter.Backend, *Stub) {
	s := &Stub{inner: b, released: make(chan struct{})}
	out := adapter.Backend{Reports: b.Reports}
	if b.SMS != nil {
		out.SMS = sender{s, b.SMS}
	}
	if b.Voice != nil {
		out.Voice = sender{s, b.Voice}
	}
	if b.SimSwap != nil {
		out.SimSwap = signals{s}
	}
	if b.Network != nil {
		out.Network = signals{s}
	}
	return out, s
}

func (s *Stub) Next(how string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = append(s.next, how)
}

func (s *Stub) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// Release lets every slow call return.
func (s *Stub) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.released:
	default:
		close(s.released)
	}
}

// take counts one call and says how it goes. A slow one waits here, whatever its deadline, as a provider that
// ignores it would.
func (s *Stub) take() string {
	s.mu.Lock()
	s.calls++
	how := Success
	if len(s.next) > 0 {
		how, s.next = s.next[0], s.next[1:]
	}
	s.mu.Unlock()
	switch how {
	case Slow:
		<-s.released
		return Success
	case Panic:
		panic("stubbed provider panic with +447700900001 and 824613 in it")
	}
	return how
}

type sender struct {
	s     *Stub
	inner provider.CodeSender
}

func (x sender) ID() string          { return x.inner.ID() }
func (x sender) Environment() string { return x.inner.Environment() }

func (x sender) Send(ctx context.Context, op provider.SendOp) provider.SendOutcome {
	switch x.s.take() {
	case Rejection:
		return provider.Rejected
	case Ambiguous:
		return provider.Ambiguous
	case Throttled:
		return provider.NotSent
	}
	return x.inner.Send(ctx, op)
}

type signals struct{ s *Stub }

func (x signals) ID() string          { return "stub" }
func (x signals) Environment() string { return "mock" }

func (x signals) CheckSimSwap(ctx context.Context, op provider.SimSwapOp) provider.SimSwapResult {
	switch x.s.take() {
	case Success:
		return x.s.inner.SimSwap.CheckSimSwap(ctx, op)
	}
	return provider.SimSwapResult{State: "unavailable", Reason: "provider_error", ObservedAt: time.Now()}
}

func (x signals) VerifyNumber(ctx context.Context, op provider.NetworkOp) provider.NetworkResult {
	switch x.s.take() {
	case Success:
		return x.s.inner.Network.VerifyNumber(ctx, op)
	}
	return provider.NetworkResult{Result: "unavailable", Reason: "provider_error", ObservedAt: time.Now()}
}
