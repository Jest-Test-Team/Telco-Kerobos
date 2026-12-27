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
	ip, err := netip.ParseAddr(r.EndUserIP)
	if err != nil || ip.Zone() != "" {
		return nil, invalid("end_user_ip")
	}
	claim := claimFrom(ctx)
	var view *View
	var refusal error // committed with what it counted and with the stored answer
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		view, refusal = nil, nil
		v, err := owned(ctx, tx, p.TenantID, id, binding, false)
		if err != nil {
			return err
		}
		if err := lockSubscriber(ctx, tx, p.TenantID, v.Subscriber); err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		src := s.sources(p.TenantID, v.InitiatorRef, v.SessionBinding, s.Keys.MAC("ip", p.TenantID, AddressKey(ip)))
		submitted := key{"submit_ip", src.address}
		if err := lock(ctx, tx, p.TenantID, submitted); err != nil {
			return err
		}
		var b blocks
		if err := cooling(ctx, tx, v, src, at, &b); err != nil {
			return err
		}
		w, err := events(ctx, tx, p.TenantID, submitted)
		if err != nil {
			return err
		}
		b.add("ip", below(w, submitsPerIP, 10*time.Minute, at))
		if err := refuse(ctx, b); err != nil {
			return err // nothing was written
		}
		if err := count(ctx, tx, p.TenantID, nil, submitted); err != nil {
			return err
		}
		var result string
		if err := tx.QueryRow(ctx, "SELECT tg.submit_code($1,$2,$3,$4,$5)", id, s.codeMAC(v, r.Code),
			src.initiator, src.session, src.address).Scan(&result); err != nil {
			return counters(err)
		}
		switch result {
		case "correct":
		case "rate_limited":
			var b blocks // another number's wrong code started a cooldown on one of these sources just now
			if err := coolings(ctx, tx, p.TenantID, v.Subscriber, src, at, &b); err != nil {
				return err
			}
			if err := b.err(); err != nil {
				return err
			}
			return rateLimited("code_checks", time.Second)
		case "not_found":
			return Fail(404, "not_found")
		case "verification_expired":
			refusal = Fail(410, "verification_expired")
		case "invalid_state":
			refusal = Fail(409, "invalid_state")
			if v.Status == "expired" {
				refusal = Fail(410, "verification_expired")
			}
		case "code_expired":
			refusal = Fail(409, "code_expired")
		case "code_incorrect":
			var left int
			if err := tx.QueryRow(ctx, `SELECT 5 - failed_attempts FROM tg.code_sends WHERE tenant_id=$1 AND verification_id=$2
				AND superseded_at IS NULL AND consumed_at IS NULL AND state IN ('accepted','ambiguous','rejected')`,
				p.TenantID, id).Scan(&left); err != nil {
				return err
			}
			refusal = &Problem{Status: 422, Code: "code_incorrect", AttemptsRemaining: &left}
		case "attempts_exhausted":
			refusal = Fail(409, "attempts_exhausted")
		default:
			return errors.New("unknown answer from submit_code")
		}
		if refusal != nil {
			return claim.finish(ctx, tx, nil, refusal)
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
		if view, err = s.view(ctx, tx, p.TenantID, id); err != nil {
			return err
		}
		crashPoint("submit.before_commit")
		return claim.finish(ctx, tx, view, nil)
	})
	if err != nil {
		return nil, err
	}
	crashPoint("submit.committed")
	return view, refusal
}
