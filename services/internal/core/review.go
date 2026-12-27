package core

// Decisions and blocking. Each is one transaction: the session is held, the database function changes the case and
// writes the audit and outbox rows, and the answer is stored under the idempotency key.

import (
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

type DecisionRequest struct {
	Decision string         `json:"decision"`
	Reason   jsontext.Value `json:"reason"`
	Version  *int           `json:"review_version"`
	Gaps     []string       `json:"acknowledged_gaps"`
}

type BlockRequest struct {
	Reason jsontext.Value `json:"reason"`
}

// Winner is the decision that came first.
type Winner struct {
	Decision         string    `json:"decision"`
	ActorDisplayName string    `json:"actor_display_name"`
	DecidedAt        time.Time `json:"decided_at"`
}

var gapNames = []string{"sim_swap", "network_number_mismatch", "no_risk_checks"}

// reasonMAC lets the audit trail show that a stored reason was not rewritten, without holding the text.
func (s *Service) reasonMAC(text string) string {
	return hex.EncodeToString(s.Keys.MAC("review-reason", text))
}

var refusals = map[string]int{"forbidden": 403, "self_review_forbidden": 403, "not_found": 404,
	"review_already_decided": 409, "review_not_pending": 409, "review_version_conflict": 409,
	"possession_not_proven": 409, "acknowledgement_required": 422, "invalid_state": 409}

func refusal(result string) error {
	// a case without an observation time cannot be approved: nothing proves possession was checked in time
	if result == "observation_missing" {
		result = "possession_not_proven"
	}
	if status, ok := refusals[result]; ok {
		return Fail(status, result)
	}
	return &Problem{Status: 500, Code: "internal_error"}
}

// Decide approves or rejects a waiting case. Of concurrent decisions exactly one wins.
func (s *Service) Decide(ctx context.Context, o *Operator, id string, r DecisionRequest) (out *OperatorView, err error) {
	if r.Decision != "approve" && r.Decision != "reject" {
		return nil, invalid("decision")
	}
	if r.Version == nil || *r.Version < 1 || *r.Version > 1<<30 {
		return nil, invalid("review_version")
	}
	seen := map[string]bool{}
	for _, g := range r.Gaps {
		if !slices.Contains(gapNames, g) || seen[g] {
			return nil, invalid("acknowledged_gaps")
		}
		seen[g] = true
	}
	reason, err := CheckReason(r.Reason)
	if err != nil {
		return nil, err
	}
	var refused error
	err = s.tx(ctx, o.TenantID, func(tx pgx.Tx) error {
		refused = nil
		if err := o.hold(ctx, tx); err != nil {
			return err
		}
		var result string
		if err := tx.QueryRow(ctx, "SELECT tg.decide_review($1,$2,$3,$4,$5,$6,$7)", id, o.ID, r.Decision == "approve",
			*r.Version, reason, s.reasonMAC(reason), append([]string{}, r.Gaps...)).Scan(&result); err != nil {
			return err
		}
		if result != "ok" {
			refused = refusal(result)
			if result == "review_already_decided" {
				var w Winner
				if err := tx.QueryRow(ctx, `SELECT CASE c.state WHEN 'approved' THEN 'approve' ELSE 'reject' END,
					o.display_name, c.decided_at FROM tg.review_cases c JOIN tg.operators o
					ON o.tenant_id = c.tenant_id AND o.operator_id = c.decided_by
					WHERE c.tenant_id=$1 AND c.verification_id=$2`, o.TenantID, id).
					Scan(&w.Decision, &w.ActorDisplayName, &w.DecidedAt); err != nil {
					return err
				}
				w.DecidedAt = w.DecidedAt.UTC()
				refused.(*Problem).Winner = &w
			}
			return nil
		}
		crashPoint("decide.written")
		if out, err = operatorView(ctx, tx, o, id, true); err != nil {
			return err
		}
		return claimFrom(ctx).finish(ctx, tx, out, nil)
	})
	if err == nil {
		err = refused
	}
	if err != nil {
		return nil, err
	}
	crashPoint("decide.committed")
	return out, nil
}

type Block struct {
	BlockedAt       time.Time `json:"blocked_at"`
	AlreadyConsumed bool      `json:"already_consumed"`
}

// BlockEvidence stops evidence for an approved case. Repeating it changes nothing.
func (s *Service) BlockEvidence(ctx context.Context, o *Operator, id string, r BlockRequest) (*Block, error) {
	reason, err := CheckReason(r.Reason)
	if err != nil {
		return nil, err
	}
	var out *Block
	var refused error
	err = s.tx(ctx, o.TenantID, func(tx pgx.Tx) error {
		refused, out = nil, nil
		if err := o.hold(ctx, tx); err != nil {
			return err
		}
		var result string
		var at *time.Time
		var consumed *bool
		if err := tx.QueryRow(ctx, "SELECT * FROM tg.block_evidence($1,$2,$3,$4)", id, o.ID, reason, s.reasonMAC(reason)).
			Scan(&result, &at, &consumed); err != nil {
			return err
		}
		if result != "ok" {
			refused = refusal(result)
			return nil
		}
		if at == nil || consumed == nil {
			return errors.New("block without a time")
		}
		crashPoint("block.written")
		out = &Block{at.UTC(), *consumed}
		return claimFrom(ctx).finish(ctx, tx, out, nil)
	})
	if err == nil {
		err = refused
	}
	if err != nil {
		return nil, err
	}
	crashPoint("block.committed")
	return out, nil
}

// MayDecide is asked before an idempotency key is looked at: a caller who may not decide neither claims a key nor
// learns what another stored. A case of another tenant answers like an absent one.
func (s *Service) MayDecide(o *Operator, id string) Authorize {
	return func(ctx context.Context) error {
		return s.tx(ctx, o.TenantID, func(tx pgx.Tx) error {
			_, err := load(ctx, tx, o.TenantID, id, false)
			return err
		})
	}
}
