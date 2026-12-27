package core

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

type SubmitRequest struct {
	Code      string `json:"code"`
	EndUserIP string `json:"end_user_ip"`
}

var codeR = regexp.MustCompile(`^[0-9]{6}$`)

// Submit checks a code. submit_code serialises every attempt for the number, so of two correct submissions at
// once exactly one is accepted.
func (s *Service) Submit(ctx context.Context, p Principal, id, binding string, r SubmitRequest) (*View, error) {
	if !codeR.MatchString(r.Code) {
		return nil, invalid("code")
	}
	if _, err := netip.ParseAddr(r.EndUserIP); err != nil {
		return nil, invalid("end_user_ip")
	}
	var view *View
	var refusal error // committed with the attempt it counted
	err := s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		view, refusal = nil, nil
		v, err := owned(ctx, tx, p.TenantID, id, binding, false)
		if err != nil {
			return err
		}
		var result string
		if err := tx.QueryRow(ctx, "SELECT tg.submit_code($1, $2)", id, s.codeMAC(v, r.Code)).Scan(&result); err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		switch result {
		case "correct":
		case "rate_limited":
			refusal = cooldown(ctx, tx, v, at)
			return nil
		case "not_found":
			return Fail(404, "not_found")
		case "verification_expired":
			return Fail(410, "verification_expired")
		case "invalid_state":
			if v.Status == "expired" {
				return Fail(410, "verification_expired")
			}
			return Fail(409, "invalid_state")
		case "code_expired":
			return Fail(409, "code_expired")
		case "code_incorrect":
			var left int
			if err := tx.QueryRow(ctx, `SELECT 5 - failed_attempts FROM tg.code_sends WHERE tenant_id=$1 AND verification_id=$2
				AND superseded_at IS NULL AND consumed_at IS NULL AND state IN ('accepted','ambiguous')`,
				p.TenantID, id).Scan(&left); err != nil {
				return err
			}
			refusal = &Problem{Status: 422, Code: "code_incorrect", AttemptsRemaining: &left}
			return nil
		case "attempts_exhausted":
			refusal = Fail(409, "attempts_exhausted")
			return nil
		default:
			return errors.New("unknown answer from submit_code")
		}
		if v, err = load(ctx, tx, p.TenantID, id, true); err != nil {
			return err
		}
		var channel, adapter string
		var consumed time.Time
		if err := tx.QueryRow(ctx, `SELECT channel, adapter_id, consumed_at FROM tg.code_sends WHERE tenant_id=$1
			AND verification_id=$2 AND consumed_at IS NOT NULL`, p.TenantID, id).Scan(&channel, &adapter, &consumed); err != nil {
			return err
		}
		method := channelMethod[channel]
		v.Method = &method
		v.observed(&consumed)
		v.observed(v.Signals.SimSwap.ObservedAt)
		if v.Signals.SimSwap.State == "" {
			v.Signals.SimSwap = evidence.Signal{State: "not_checked", Reason: "not_requested"}
		}
		if err := s.decide(ctx, tx, v, false, true, at); err != nil {
			return err
		}
		view, err = s.view(ctx, tx, p.TenantID, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return view, refusal
}
