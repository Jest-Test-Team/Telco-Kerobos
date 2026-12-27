package core

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// Sweep writes what time has done: expiry of flows and review cases, sends that never reported, and the
// purges of postgres.md §9 that phase 1 needs. It runs as the worker role.
func (s *Service) Sweep(ctx context.Context) error {
	w := s.DB.Worker
	// sends left behind by a crash are never repeated: "sending" becomes unknown, "pending" was never tried
	rows, err := w.Query(ctx, `SELECT tenant_id, operation_id::text, verification_id, channel, adapter_id, state
		FROM tg.code_sends WHERE state IN ('pending','sending') AND created_at < tg.clock() - interval '30 seconds'`)
	if err != nil {
		return err
	}
	type stuck struct {
		op             provider.SendOp
		adapter, state string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x stuck, err error) {
		err = r.Scan(&x.op.Tenant, &x.op.OperationID, &x.op.VerificationID, &x.op.Channel, &x.adapter, &x.state)
		return x, err
	})
	if err != nil {
		return err
	}
	for _, x := range list {
		outcome := provider.Ambiguous
		if x.state == "pending" {
			outcome = provider.NotSent
		}
		if err := s.settle(ctx, x.op, x.adapter, outcome); err != nil {
			return err
		}
	}
	if _, err := w.Exec(ctx, `UPDATE tg.verifications SET status='expired', completed_at=expires_at, phone_ciphertext=NULL
		WHERE status IN ('checking_network','code_available','code_sent') AND expires_at <= tg.clock()`); err != nil {
		return err
	}
	rows, err = w.Query(ctx, `SELECT tenant_id, verification_id FROM tg.review_cases WHERE state='pending'
		AND expires_at <= tg.clock() LIMIT 500`)
	if err != nil {
		return err
	}
	cases, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x [2]string, err error) {
		err = r.Scan(&x[0], &x[1])
		return x, err
	})
	if err != nil {
		return err
	}
	for _, c := range cases {
		if err := db.InTenant(ctx, w, c[0], func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "SELECT tg.expire_review($1, $2)", c[0], c[1])
			return err
		}); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`UPDATE tg.verifications SET phone_ciphertext=NULL WHERE phone_ciphertext IS NOT NULL AND expires_at <= tg.clock()`,
		`UPDATE tg.subscribers SET sim_swap_swapped_at=NULL, sim_swap_undated_since=NULL, sim_swap_dated_at=NULL,
			sim_swap_observed_at=NULL, sim_swap_until=NULL WHERE sim_swap_until < tg.clock()`,
		`UPDATE tg.subscribers SET sim_swap_cleared_at=NULL WHERE sim_swap_cleared_at < tg.clock() - interval '1 hour'`,
		`DELETE FROM tg.subscribers s WHERE s.last_seen_at < tg.clock() - interval '25 hours' AND s.sim_swap_until IS NULL
			AND s.sim_swap_cleared_at IS NULL AND NOT EXISTS (SELECT 1 FROM tg.verifications v
			WHERE v.tenant_id=s.tenant_id AND v.subscriber_id=s.subscriber_id)`,
		`DELETE FROM mock.demo_messages WHERE expires_at <= tg.clock()`,
		`DELETE FROM mock.scenarios WHERE created_at < tg.clock() - interval '1 day'`,
		`DELETE FROM tg.limit_events WHERE at < tg.clock() - interval '25 hours'`,
		`DELETE FROM tg.idempotency WHERE expires_at <= tg.clock()`,
	} {
		if _, err := w.Exec(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// RunSweeper sweeps every second until ctx ends.
func (s *Service) RunSweeper(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
				s.Log.Error("sweep failed", "error", db.Safe(err))
			}
		}
	}
}
