package core

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/policy"
)

// save writes the flow columns of a verification that was still in progress when it was locked.
func save(ctx context.Context, tx pgx.Tx, v *verification) error {
	_, err := tx.Exec(ctx, `UPDATE tg.verifications SET status=$3, method=$4, possession=$5, sim_swap_state=$6,
		signals=$7, network_check=$8, system_decision=$9, decision=$10, decision_source=$11, decision_reasons=$12,
		oldest_observed_at=$13, phone_ciphertext=$14, completed_at=$15, collect_by=$16
		WHERE tenant_id=$1 AND verification_id=$2`,
		v.Tenant, v.ID, v.Status, v.Method, v.Possession, v.Signals.SimSwap.State, v.Signals, v.Network,
		v.SystemDecision, v.Decision, v.Source, v.Reasons, v.OldestObserved, v.Phone, v.Completed, v.CollectBy)
	return err
}

func (v *verification) observed(t *time.Time) {
	if t != nil && (v.OldestObserved == nil || t.Before(*v.OldestObserved)) {
		v.OldestObserved = t
	}
}

// decide applies policy to a locked, in-progress verification and writes the result. It is the only place a
// verification becomes allowed. proven says possession of the number has just been shown.
func (s *Service) decide(ctx context.Context, tx pgx.Tx, v *verification, simPending, proven bool, at time.Time) error {
	rules, err := loadRules(ctx, tx, v.Tenant, v.Purpose, v.PolicyVersion)
	if err != nil {
		return err
	}
	if proven {
		v.Possession = "verified"
	}
	// Signals first: the memory test reads this verification's own answer from the row. A detection is written
	// only together with its deny (a schema constraint), and needs no memory test.
	var remembered bool
	if !simPending && v.Signals.SimSwap.State != "detected" {
		if err := save(ctx, tx, v); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, "SELECT tg.remembered_swap_applies($1)", v.ID).Scan(&remembered); err != nil {
			return err
		}
	}
	out := policy.Evaluate(policy.Input{Rules: rules, Signals: v.Signals, SimPending: simPending,
		Proven: proven, Remembered: remembered})
	v.Reasons = out.Reasons
	final := func(status, decision string) {
		source := "policy"
		v.Status, v.Decision, v.SystemDecision, v.Source = status, &decision, &decision, &source
		v.Completed, v.Phone = &at, nil
	}
	switch out.Decision {
	case policy.Deny:
		final("denied", "deny")
	case policy.Allow:
		final("verified", "allow")
		by := at.Add(5 * time.Minute)
		for _, limit := range []time.Time{v.TxnExpires, v.OldestObserved.Add(evidenceOf)} {
			if limit.Before(by) {
				by = limit
			}
		}
		v.CollectBy = &by
	case policy.Review:
		if err := save(ctx, tx, v); err != nil {
			return err
		}
		wait := 20 * time.Minute
		if v.script == "review_expires_quickly" {
			wait = 20 * time.Second
		}
		var result string
		if err := tx.QueryRow(ctx, "SELECT tg.queue_review($1, make_interval(secs => $2), $3)", v.ID,
			wait.Seconds(), v.script == "review_queue_full").Scan(&result); err != nil {
			return err
		}
		if !slices.Contains([]string{"queued", "denied", "expired", "queue_full"}, result) {
			return &Problem{Status: 500, Code: "internal_error"}
		}
		return nil // queue_review wrote the outcome
	}
	return save(ctx, tx, v)
}
