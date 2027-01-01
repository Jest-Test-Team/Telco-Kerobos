package core

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/router"
)

// providerRetry is the Retry-After of a provider_unavailable with no open circuit to wait for.
const providerRetry = 5

// noProvider is the answer when no adapter can take a send. seconds 0 means no circuit is open.
func noProvider(wait time.Duration) error {
	secs := providerRetry
	if wait > 0 {
		secs = min(max(int((wait+time.Second-1)/time.Second), 1), 30)
	}
	return &Problem{Status: 503, Code: "provider_unavailable", RetryAfter: secs}
}

// probe asks an adapter that is a process of its own what it is, before a circuit lets a call through. A provider
// inside this process has nothing to be asked.
func probe(p provider.Named) func(context.Context) error {
	c, ok := p.(*adapter.Client)
	if !ok {
		return func(context.Context) error { return nil }
	}
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, err := c.Describe(ctx)
		return err
	}
}

func (s *Service) acquire(ctx context.Context, p provider.Named, capability, tenant string) (*router.Call, error) {
	return s.Router.Acquire(ctx, p.ID(), capability, tenant, probe(p))
}

// judged is an answer with what it says about the adapter.
type judged[T any] struct {
	answer T
	how    router.Outcome
}

// outcomeOf reads what an adapter said about a call, or else goes by the answer alone.
func outcomeOf(r adapter.Result, byAnswer router.Outcome) router.Outcome {
	switch {
	case r.Fault:
		return router.Failure
	case r.Reason == wire.ReasonBusy || r.Reason == wire.ReasonUnsupported:
		return router.Neutral
	}
	return byAnswer
}

func sendAnswered(o provider.SendOutcome) router.Outcome {
	switch o {
	case provider.Accepted:
		return router.Success
	case provider.Rejected:
		return router.Neutral
	}
	return router.Failure
}

func signalAnswered(state, reason string) router.Outcome {
	if state == "unavailable" && (reason == "timeout" || reason == "provider_error") {
		return router.Failure
	}
	return router.Success
}

// carry makes a call in a slot: it is given back when the call has ended, and what the caller saw of it is
// recorded, also when that is that no answer came in time. A failure that a demo_scenario asked for says nothing
// about the adapter: otherwise five simulated cases would close it to everybody. failed says that the call counts
// against the adapter. A circuit that opens or closes is logged.
func carry[T any](ctx context.Context, log *slog.Logger, slot *router.Call, adapterID, capability string,
	limit time.Duration, about router.Subject, script string, lost T,
	fn func(context.Context) judged[T]) (answer T, failed bool) {
	got := call(ctx, limit, func(ctx context.Context) judged[T] {
		defer slot.Release()
		return fn(ctx)
	}, judged[T]{lost, router.Failure})
	if script != "" && got.how == router.Failure {
		got.how = router.Neutral
	}
	switch slot.Report(got.how, about) {
	case router.Opened:
		log.Warn("circuit opened", "adapter", adapterID, "capability", capability)
	case router.Closed:
		log.Info("circuit closed", "adapter", adapterID, "capability", capability)
	}
	return got.answer, got.how == router.Failure
}

// sendThrough hands one send to one adapter.
func (s *Service) sendThrough(ctx context.Context, sender provider.CodeSender, slot *router.Call,
	limit time.Duration, about router.Subject, op provider.SendOp) provider.SendOutcome {
	outcome, _ := carry(ctx, s.Log, slot, sender.ID(), channelCapability[op.Channel], limit, about, op.Script, provider.Ambiguous,
		func(ctx context.Context) judged[provider.SendOutcome] {
			if c, ok := sender.(*adapter.Client); ok {
				o, r := c.SendResult(ctx, op)
				how := outcomeOf(r, sendAnswered(o))
				if o == provider.NotSent && !r.Fault {
					how = router.Neutral // busy, or cancelled
				}
				return judged[provider.SendOutcome]{o, how}
			}
			// a provider inside this process is handed nothing after the deadline either
			if d, ok := ctx.Deadline(); ok && passed(d) {
				return judged[provider.SendOutcome]{provider.NotSent, router.Neutral}
			}
			o := sender.Send(ctx, op)
			return judged[provider.SendOutcome]{o, sendAnswered(o)}
		})
	return outcome
}

// signalFailed logs a signal call that was made and brought no answer. A call refused for an open circuit or a full
// slot is not logged: that would be a line for every request while an adapter is out.
func (s *Service) signalFailed(failed bool, adapterID, capability, reason string) {
	if failed && (reason == "timeout" || reason == "provider_error") {
		s.Log.Warn("signal call failed", "adapter", adapterID, "capability", capability, "reason", reason)
	}
}

// about says whom a call concerns, the number as a keyed hash.
func (s *Service) about(t provider.Target) router.Subject {
	return router.Subject{Tenant: t.Tenant, Verification: t.VerificationID, Number: string(s.Keys.MAC("circuit", t.Number))}
}

// noSlot is the reason a signal carries when no call was made.
func noSlot(err error) string {
	var no *router.Unavailable
	if errors.As(err, &no) && no.Open {
		return "circuit_open"
	}
	return "provider_error"
}

// askSimSwap makes the SIM swap call. once: the failure counts at most once for the tenant in a run.
func (s *Service) askSimSwap(ctx context.Context, t provider.Target, window int, once bool) provider.SimSwapResult {
	p := s.Providers.SimSwap
	without := func(reason string) provider.SimSwapResult {
		return provider.SimSwapResult{State: "unavailable", Reason: reason, Source: p.ID(), Environment: p.Environment()}
	}
	slot, err := s.acquire(ctx, p, wire.CapSimSwap, t.Tenant)
	if err != nil {
		return without(noSlot(err))
	}
	about := s.about(t)
	about.OncePerTenant = once
	op := provider.SimSwapOp{Target: t, WindowHours: window}
	got, failed := carry(ctx, s.Log, slot, p.ID(), wire.CapSimSwap, s.Timeouts.SimSwap, about, t.Script, without("timeout"),
		func(ctx context.Context) judged[provider.SimSwapResult] {
			if c, ok := p.(*adapter.Client); ok {
				got, r := c.SimSwapResult(ctx, op)
				return judged[provider.SimSwapResult]{got, outcomeOf(r, signalAnswered(got.State, got.Reason))}
			}
			got := p.CheckSimSwap(ctx, op)
			return judged[provider.SimSwapResult]{got, signalAnswered(got.State, got.Reason)}
		})
	s.signalFailed(failed, p.ID(), wire.CapSimSwap, got.Reason)
	return got
}

// askNetwork makes the number verification call.
func (s *Service) askNetwork(ctx context.Context, op provider.NetworkOp) provider.NetworkResult {
	p := s.Providers.Network
	without := func(reason string) provider.NetworkResult {
		return provider.NetworkResult{Result: "unavailable", Reason: reason, Source: p.ID(), Environment: p.Environment()}
	}
	slot, err := s.acquire(ctx, p, wire.CapNetwork, op.Tenant)
	if err != nil {
		return without(noSlot(err))
	}
	got, failed := carry(ctx, s.Log, slot, p.ID(), wire.CapNetwork, s.Timeouts.Network, s.about(op.Target), op.Script, without("timeout"),
		func(ctx context.Context) judged[provider.NetworkResult] {
			if c, ok := p.(*adapter.Client); ok {
				got, r := c.NetworkResult(ctx, op)
				return judged[provider.NetworkResult]{got, outcomeOf(r, signalAnswered(got.Result, got.Reason))}
			}
			got := p.VerifyNumber(ctx, op)
			return judged[provider.NetworkResult]{got, signalAnswered(got.Result, got.Reason)}
		})
	s.signalFailed(failed, p.ID(), wire.CapNetwork, got.Reason)
	return got
}

var channelCapability = map[string]string{"sms": wire.CapSMS, "voice": wire.CapVoice}

// eligible is the senders of a channel that the tenant allows (an empty list allows all) and that serve the
// country, in the configured order of preference.
func (s *Service) eligible(channel, country string, allowed []string) (out []provider.CodeSender) {
	for _, sender := range s.Providers.Senders[channel] {
		if len(allowed) > 0 && !slices.Contains(allowed, sender.ID()) {
			continue
		}
		if c, ok := sender.(*adapter.Client); ok && !c.Serves(channelCapability[channel], country) {
			continue
		}
		out = append(out, sender)
	}
	return out
}

// probeDue goes through the senders in order as far as the first whose circuit lets a call through, asking one
// that is due what it is. Those after it are left alone: a send does not wait for them.
func (s *Service) probeDue(ctx context.Context, channel string, senders []provider.CodeSender) {
	for _, sender := range senders {
		if !s.Router.Probe(ctx, sender.ID(), channelCapability[channel], probe(sender)) {
			return
		}
	}
}

// firstFree takes a slot at the first of the senders that has one and whose circuit lets a call through, and
// gives that sender with those after it. It does not wait for anything, so it may be called in a transaction;
// probeDue has asked the adapters before.
func (s *Service) firstFree(ctx context.Context, channel, tenant string,
	senders []provider.CodeSender) (*router.Call, []provider.CodeSender, error) {
	var wait time.Duration
	for i, sender := range senders {
		slot, err := s.Router.Acquire(ctx, sender.ID(), channelCapability[channel], tenant, nil)
		if err == nil {
			return slot, senders[i:], nil
		}
		var no *router.Unavailable
		if errors.As(err, &no) && no.Open && (wait == 0 || no.Wait < wait) {
			wait = no.Wait
		}
	}
	return nil, nil, noProvider(wait)
}
