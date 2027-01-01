package core

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/adapter/wire"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// reportsFrom is the adapter process of that name that carries codes, or nil. A provider inside this process
// sends no callbacks.
func (s *Service) reportsFrom(id string) *adapter.Client {
	for _, senders := range s.Providers.Senders {
		for _, sender := range senders {
			if c, ok := sender.(*adapter.Client); ok && c.Name == id {
				return c
			}
		}
	}
	return nil
}

// Callback takes a provider's delivery reports. The bytes go to the adapter as they came; only what it
// authenticates counts. No report causes a call.
func (s *Service) Callback(ctx context.Context, adapterID string, headers []provider.Header, body []byte) error {
	c := s.reportsFrom(adapterID)
	if c == nil {
		return Fail(404, "not_found")
	}
	// slots of their own, and nothing is reported to the circuit
	slot, err := s.Router.Acquire(ctx, adapterID, wire.CapReports, "", nil)
	if err != nil {
		return &Problem{Status: 429, Code: "rate_limited", LimitScope: "global", RetryAfter: 1}
	}
	defer slot.Release()
	limited, cancel := context.WithTimeout(ctx, s.Timeouts.SimSwap)
	defer cancel()
	reports, err := c.Reports(limited, headers, body)
	switch {
	case errors.Is(err, adapter.ErrRefused):
		return Fail(401, "unauthorized")
	case errors.Is(err, adapter.ErrBusy):
		return &Problem{Status: 429, Code: "rate_limited", LimitScope: "global", RetryAfter: 1}
	case err != nil:
		s.Log.Error("callback not read", "adapter", adapterID, "error", err.Error())
		return &Problem{Status: 503, Code: "service_unavailable", RetryAfter: providerRetry}
	}
	for _, r := range reports {
		if err := s.report(context.WithoutCancel(ctx), adapterID, r); err != nil {
			return err
		}
	}
	return nil
}

var uuidR = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// report records one authenticated report, once, with its effect in the same transaction. It takes the locks in
// the order settle does.
func (s *Service) report(ctx context.Context, adapterID string, r provider.Report) error {
	if !uuidR.MatchString(r.OperationID) { // no dispatch has such an id
		s.Log.Warn("callback about no dispatch of this adapter", "adapter", adapterID)
		return nil
	}
	r.OperationID = strings.ToLower(r.OperationID)
	return db.InTenant(ctx, s.DB.Worker, r.Tenant, func(tx pgx.Tx) error {
		var verification, state string
		var attempt int
		var outcome *string
		// matched to the dispatch: this adapter was called for this tenant's operation
		err := tx.QueryRow(ctx, `SELECT c.verification_id FROM tg.code_sends c JOIN tg.code_attempts a
			USING (tenant_id, operation_id) WHERE c.tenant_id=$1 AND c.operation_id=$2 AND a.adapter_id=$3`,
			r.Tenant, r.OperationID, adapterID).Scan(&verification)
		if errors.Is(err, pgx.ErrNoRows) {
			s.Log.Warn("callback about no dispatch of this adapter", "adapter", adapterID)
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tg.verifications WHERE tenant_id=$1 AND verification_id=$2
			FOR UPDATE`, r.Tenant, verification); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT state FROM tg.code_sends WHERE tenant_id=$1 AND operation_id=$2 FOR UPDATE`,
			r.Tenant, r.OperationID).Scan(&state); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO tg.callback_events (adapter_id, event_id) VALUES ($1,$2)
			ON CONFLICT DO NOTHING`, adapterID, r.EventID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		// "delivered" is never taken back
		if err := tx.QueryRow(ctx, `UPDATE tg.code_attempts SET delivery = CASE WHEN $4 = 'accepted' THEN $4
			ELSE coalesce(delivery, $4) END WHERE tenant_id=$1 AND operation_id=$2 AND adapter_id=$3
			RETURNING attempt, outcome`, r.Tenant, r.OperationID, adapterID, string(r.Outcome)).Scan(&attempt, &outcome); err != nil {
			return err
		}
		switch {
		case outcome == nil: // in flight: settle applies it
		case *outcome == string(provider.NotSent) && r.Outcome == provider.Accepted:
			return deliveredAfterNotSent(ctx, tx, r.Tenant, r.OperationID, adapterID)
		case *outcome == string(provider.Ambiguous) && state == string(provider.Ambiguous):
			for _, q := range []string{
				`UPDATE tg.code_sends SET state=$3 WHERE tenant_id=$1 AND operation_id=$2`,
				`UPDATE tg.code_attempts SET outcome=$3 WHERE tenant_id=$1 AND operation_id=$2 AND outcome='ambiguous'`,
			} {
				if _, err := tx.Exec(ctx, q, r.Tenant, r.OperationID, string(r.Outcome)); err != nil {
					return err
				}
			}
			// booked once: what 24 hours have booked already stays as it is
			_, err := tx.Exec(ctx, `UPDATE tg.spend SET state='spent' WHERE tenant_id=$1 AND operation_id=$2
				AND state='reserved'`, r.Tenant, r.OperationID)
			return err
		}
		return nil
	})
}

// deliveredAfterNotSent is the only sign there is of a message sent twice, or of an adapter that does not tell the
// truth. It raises an alarm that a person clears.
func deliveredAfterNotSent(ctx context.Context, tx pgx.Tx, tenant, operation, adapterID string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO tg.alarms (tenant_id, kind) VALUES ($1,'delivered_after_not_sent')
		ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO UPDATE SET last_at = tg.clock()`, tenant); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO tg.audit_events (tenant_id, actor_type, actor_id, action, target_id)
		VALUES ($1,'system',$2,'send.delivered_after_not_sent',$3)`, tenant, adapterID, operation)
	return err
}
