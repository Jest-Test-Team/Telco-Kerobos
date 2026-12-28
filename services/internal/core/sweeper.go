package core

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// expire writes what has run out: flows and review cases, sends that never reported, numbers and demo messages
// past their time. It runs as the worker role.
func (s *Service) expire(ctx context.Context) error {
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
		if err := s.settle(ctx, x.op, x.adapter, outcome, x.state); err != nil {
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
		`DELETE FROM mock.demo_messages WHERE expires_at <= tg.clock()`,
	} {
		if _, err := w.Exec(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

// purge is one retention rule of postgres.md §9: rows are deleted or emptied in batches, so that no statement
// holds many of them at once.
type purge struct{ table, where, set string }

const batch = 1000

// Every join and condition keeps to one tenant's own rows.
var purges = []purge{
	{table: "tg.subscribers", set: `sim_swap_swapped_at=NULL, sim_swap_undated_since=NULL, sim_swap_dated_at=NULL,
		sim_swap_observed_at=NULL, sim_swap_until=NULL`, where: "sim_swap_until < tg.clock()"},
	{table: "tg.subscribers", set: "sim_swap_cleared_at=NULL", where: "sim_swap_cleared_at < tg.clock() - interval '1 hour'"},
	// numbers seen only by the standalone check
	{table: "tg.subscribers", where: `NOT has_verification AND last_seen_at < tg.clock() - interval '25 hours'
		AND sim_swap_until IS NULL AND sim_swap_cleared_at IS NULL`},
	// verifications and what hangs from them, after 90 days, children first
	{table: "tg.review_cases", where: `(tenant_id, verification_id) IN (SELECT tenant_id, verification_id
		FROM tg.verifications WHERE created_at < tg.clock() - interval '90 days')`},
	{table: "tg.code_sends", where: `(tenant_id, verification_id) IN (SELECT tenant_id, verification_id
		FROM tg.verifications WHERE created_at < tg.clock() - interval '90 days')`},
	{table: "tg.evidence_issues", where: `(tenant_id, verification_id) IN (SELECT tenant_id, verification_id
		FROM tg.verifications WHERE created_at < tg.clock() - interval '90 days')`},
	{table: "tg.verifications", where: `created_at < tg.clock() - interval '90 days' AND NOT EXISTS (SELECT 1
		FROM tg.review_cases c WHERE c.tenant_id = verifications.tenant_id
		AND c.verification_id = verifications.verification_id)`},
	{table: "tg.review_reasons", set: "reason=NULL, redacted_at=tg.clock()",
		where: "redacted_at IS NULL AND created_at < tg.clock() - interval '90 days'"},
	{table: "tg.outbox", where: "created_at < tg.clock() - interval '90 days'"},
	{table: "mock.scenarios", where: "created_at < tg.clock() - interval '90 days'"},
	// 13 months idle, never while a detection is remembered
	{table: "tg.subscribers", where: `last_seen_at < tg.clock() - interval '13 months' AND sim_swap_until IS NULL
		AND NOT EXISTS (SELECT 1 FROM tg.verifications v WHERE v.tenant_id = subscribers.tenant_id
		AND v.subscriber_id = subscribers.subscriber_id)`},
	{table: "tg.idempotency", where: "expires_at <= tg.clock()"},
	{table: "tg.limit_events", where: "at < tg.clock() - interval '25 hours'"},
	{table: "tg.code_stats", where: "at < tg.clock() - interval '25 hours'"},
	// a bucket idle for longer than it takes to fill says nothing; made-up addresses must not pile up
	{table: "tg.rate_buckets", where: "tat < tg.clock() - interval '5 minutes'"},
	// kept a day after they end: a repeat within it is longer
	{table: "tg.cooldowns", where: "blocked_until < tg.clock() - interval '24 hours'"},
	{table: "tg.attack_modes", where: "until < tg.clock() - interval '25 hours'"},
	// sign-ins never completed, and sessions a day after their end
	{table: "tg.oidc_states", where: "expires_at <= tg.clock()"},
	{table: "tg.operator_sessions", where: "ends_at < tg.clock() - interval '24 hours'"},
	{table: "tg.alarms", where: "cleared_at < tg.clock() - interval '90 days'"},
	{table: "tg.spend", where: "at < tg.clock() - interval '13 months'"},
}

// alarmsClear closes what is no longer so.
const alarmsClear = `UPDATE tg.alarms a SET cleared_at = tg.clock() WHERE cleared_at IS NULL AND (
	a.kind = 'elevated_mode' AND NOT EXISTS (SELECT 1 FROM tg.attack_modes m WHERE m.tenant_id = a.tenant_id
		AND m.until > tg.clock())
	OR a.kind = 'destination_velocity' AND NOT EXISTS (SELECT 1 FROM tg.cooldowns c WHERE c.tenant_id = a.tenant_id
		AND c.scope = 'destination' AND c.blocked_until > tg.clock())
	OR a.kind LIKE 'spend\_%' AND (SELECT coalesce(sum(s.amount_minor), 0) * 100 FROM tg.spend s
		WHERE s.state <> 'released' AND (a.tenant_id = '*' OR s.tenant_id = a.tenant_id) AND s.at > tg.clock()
		- CASE WHEN a.kind LIKE 'spend\_1h%' THEN interval '1 hour' ELSE interval '24 hours' END)
		< (SELECT CASE WHEN a.kind LIKE 'spend\_1h%' THEN b.daily_cap_minor / 10 ELSE b.daily_cap_minor END
		   FROM tg.budgets b WHERE b.budget_id = a.tenant_id) * split_part(a.kind, '_', 3)::int
	OR a.kind = 'unreconciled_spend' AND a.last_at < tg.clock() - interval '24 hours'
	-- a full queue: no one turned away for 5 minutes and less than half the cap waiting
	OR a.kind IN ('review_queue_full', 'review_queue_half')
		AND (a.kind = 'review_queue_half' OR a.last_at < tg.clock() - interval '5 minutes')
		AND (SELECT count(*) * 2 FROM tg.review_cases r WHERE r.tenant_id = a.tenant_id AND r.state = 'pending'
			AND r.expires_at > tg.clock()) < (SELECT t.max_pending_reviews FROM tg.tenants t WHERE t.tenant_id = a.tenant_id)
	OR a.kind LIKE 'review\_rate:%' AND (SELECT count(*) FROM tg.audit_events e WHERE e.tenant_id = a.tenant_id
		AND e.action = 'review.approved' AND e.actor_id = split_part(a.kind, ':', 2)
		AND e.occurred_at > tg.clock() - interval '1 hour') <= 20)`

// spendUnreconciled books a reservation whose outcome is still unknown after 24 hours as spent, and says so.
const spendUnreconciled = `WITH booked AS (UPDATE tg.spend SET state = 'spent' WHERE state = 'reserved'
	AND at < tg.clock() - interval '24 hours' RETURNING tenant_id)
	INSERT INTO tg.alarms (tenant_id, kind) SELECT DISTINCT tenant_id, 'unreconciled_spend' FROM booked
	ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO UPDATE SET last_at = tg.clock()`

// Retain does the retention jobs, clears and logs alarms and keeps the audit partitions ahead.
func (s *Service) Retain(ctx context.Context) error {
	w := s.DB.Worker
	for _, p := range purges {
		verb := "DELETE FROM " + p.table
		if p.set != "" {
			verb = "UPDATE " + p.table + " SET " + p.set
		}
		q := fmt.Sprintf("%s WHERE ctid = ANY (ARRAY(SELECT ctid FROM %s WHERE %s LIMIT %d))", verb, p.table, p.where, batch)
		for {
			tag, err := w.Exec(ctx, q)
			if err != nil {
				return fmt.Errorf("retention of %s: %w", p.table, err)
			}
			if tag.RowsAffected() < batch {
				break
			}
		}
	}
	for _, q := range []string{spendUnreconciled, alarmsClear, "SELECT tg.ensure_audit_partitions()"} {
		if _, err := w.Exec(ctx, q); err != nil {
			return err
		}
	}
	return s.logAlarms(ctx)
}

// logAlarms writes each new alarm to the log once, whichever replica sees it first.
func (s *Service) logAlarms(ctx context.Context) error {
	rows, err := s.DB.Worker.Query(ctx, `UPDATE tg.alarms SET logged_at = tg.clock() WHERE logged_at IS NULL
		RETURNING tenant_id, kind`)
	if err != nil {
		return err
	}
	var tenant, kind string
	_, err = pgx.ForEachRow(rows, []any{&tenant, &kind}, func() error {
		s.Log.Warn("alarm", "tenant", tenant, "kind", kind)
		return nil
	})
	return err
}

// Sweep writes everything that time has done, retention included.
func (s *Service) Sweep(ctx context.Context) error {
	if err := s.expire(ctx); err != nil {
		return err
	}
	return s.Retain(ctx)
}

// RunSweeper expires every second and does the retention jobs every minute, until ctx ends.
func (s *Service) RunSweeper(ctx context.Context) {
	var trail sync.WaitGroup
	trail.Go(func() { s.runTrail(ctx) })
	defer trail.Wait()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		err := s.expire(ctx)
		if err == nil && n%60 == 0 {
			err = s.Retain(ctx)
		} else if err == nil {
			err = s.logAlarms(ctx)
		}
		if err != nil && ctx.Err() == nil {
			s.Log.Error("sweep failed", "error", db.Safe(err))
		}
	}
}
