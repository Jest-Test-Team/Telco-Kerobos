package core

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

const (
	freshness  = 30 * time.Second // an older observation is no answer
	simMaxAge  = 60 * time.Second // a send re-checks after this
	evidenceOf = 30 * time.Minute // the oldest observation that may still be signed
)

// simAnswer is a provider's SIM swap answer after the core has judged whether it is usable.
type simAnswer struct {
	evidence.Signal
	swappedAt *time.Time
}

// checkSim asks the provider. The answer still has to pass judge with database time.
func (s *Service) checkSim(ctx context.Context, t provider.Target, window int) provider.SimSwapResult {
	p := s.Providers.SimSwap
	return call(ctx, s.Timeouts.SimSwap, func(ctx context.Context) provider.SimSwapResult {
		return p.CheckSimSwap(ctx, provider.SimSwapOp{Target: t, WindowHours: window})
	}, provider.SimSwapResult{State: "unavailable", Reason: "timeout", Source: p.ID(), Environment: p.Environment()})
}

// usable gives the reason an observation must be discarded, or "". A missing time means "now" (a timeout).
func usable(observed *time.Time, at time.Time) string {
	if observed.IsZero() {
		*observed = at
	}
	switch {
	case at.Sub(*observed) > freshness:
		return "stale_response"
	case observed.Sub(at) > freshness:
		return "mismatched_response"
	}
	return ""
}

func judgeSim(r provider.SimSwapResult, window int, at time.Time) simAnswer {
	bad := usable(&r.ObservedAt, at)
	observed := r.ObservedAt.UTC().Truncate(time.Microsecond)
	a := simAnswer{Signal: evidence.Signal{State: r.State, Reason: r.Reason, Source: r.Source,
		Environment: r.Environment, ObservedAt: &observed, WindowHours: window}, swappedAt: r.SwappedAt}
	switch {
	case bad != "":
		a.State, a.Reason, a.swappedAt = "unavailable", bad, nil
	case r.State != "detected" && r.State != "not_detected" && r.State != "unavailable":
		a.State, a.Reason = "unavailable", "provider_error"
	case r.State != "unavailable":
		a.Reason = ""
	}
	return a
}

// remember feeds a usable answer to the memory of the number (postgres.md §5.3). The caller holds the
// subscriber row lock.
func remember(ctx context.Context, tx pgx.Tx, subscriber string, a simAnswer) (err error) {
	switch a.State {
	case "detected":
		_, err = tx.Exec(ctx, "SELECT tg.record_sim_swap($1, $2, $3)", subscriber, a.ObservedAt, a.swappedAt)
	case "not_detected":
		_, err = tx.Exec(ctx, "SELECT tg.record_no_sim_swap($1, $2, $3)", subscriber, a.ObservedAt, a.WindowHours)
	}
	return err
}

func lockSubscriber(ctx context.Context, tx pgx.Tx, tenant, subscriber string) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM tg.subscribers WHERE tenant_id = $1 AND subscriber_id = $2
		FOR NO KEY UPDATE`, tenant, subscriber)
	return err
}
