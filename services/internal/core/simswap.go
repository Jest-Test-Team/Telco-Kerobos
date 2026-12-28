package core

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

type SimSwapRequest struct {
	PhoneNumber string  `json:"phone_number"`
	Country     *string `json:"country"`
	Purpose     string  `json:"purpose"`
	MaxAgeHours *int    `json:"max_age_hours"`
	EndUserIP   *string `json:"end_user_ip"`
}

type SimSwapResponse struct {
	SimSwap             evidence.Signal `json:"sim_swap"`
	RecommendedDecision string          `json:"recommended_decision"`
}

// CheckSimSwap answers for one number. It proves no possession, so it never recommends review.
func (s *Service) CheckSimSwap(ctx context.Context, p Principal, r SimSwapRequest) (*SimSwapResponse, error) {
	window := 240
	if r.MaxAgeHours != nil {
		window = *r.MaxAgeHours
	}
	if window < 1 || window > 2400 || !slices.Contains(purposes, r.Purpose) || r.PhoneNumber == "" ||
		len(r.PhoneNumber) > 32 || r.Country != nil && !countryR.MatchString(*r.Country) {
		return nil, invalid("phone_number, country, purpose or max_age_hours")
	}
	num, err := normalise(r.PhoneNumber, deref(r.Country))
	if err != nil {
		return nil, Fail(422, "invalid_number")
	}
	claim := claimFrom(ctx)
	// Counted before the provider is asked, and once only for one key.
	if claim.ref() == "" {
		err := s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
			at, err := now(ctx, tx)
			if err != nil {
				return err
			}
			k := key{"number_simswap", s.Keys.MAC("lookup", p.TenantID, num.e164)}
			if err := perWindow(ctx, tx, p.TenantID, "number", k, simPerNumber, hour, at); err != nil {
				return err
			}
			return claim.mark(ctx, tx, "counted")
		})
		if err != nil {
			return nil, err
		}
	}
	crashPoint("simswap.counted")
	got := s.askSimSwap(ctx, provider.Target{Tenant: p.TenantID, Number: num.e164}, window, true)
	var out *SimSwapResponse
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		rules, err := loadRules(ctx, tx, p.TenantID, r.Purpose, 0)
		if err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		a := judgeSim(got, window, at)
		// Only a usable answer creates a subscriber and touches the memory.
		var subscriber string
		if a.State == "unavailable" {
			err = tx.QueryRow(ctx, `SELECT coalesce((SELECT subscriber_id::text FROM tg.subscriber_lookups
				WHERE tenant_id=$1 AND key_version=1 AND number_hmac=$2), '')`,
				p.TenantID, s.Keys.MAC("lookup", p.TenantID, num.e164)).Scan(&subscriber)
		} else {
			subscriber, err = s.subscriber(ctx, tx, p.TenantID, num.e164)
		}
		if err != nil {
			return err
		}
		inForce := false
		if subscriber != "" {
			if err := lockSubscriber(ctx, tx, p.TenantID, subscriber); err != nil {
				return err
			}
			if err := remember(ctx, tx, subscriber, a); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT coalesce(sim_swap_until >= tg.clock(), false) FROM tg.subscribers
				WHERE tenant_id=$1 AND subscriber_id=$2`, p.TenantID, subscriber).Scan(&inForce); err != nil {
				return err
			}
		}
		recommend := "allow"
		if a.State == "detected" || inForce || a.State == "unavailable" && slices.Contains(rules.Required, "sim_swap") {
			recommend = "deny"
		}
		target := subscriber
		if target == "" {
			target = "unknown"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tg.audit_events (tenant_id, actor_type, actor_id, action, target_id, detail)
			VALUES ($1,'api_key',$2,'sim_swap.check',$3, jsonb_build_object('state', $4::text))`,
			p.TenantID, p.KeyID, target, a.State); err != nil {
			return err
		}
		out = &SimSwapResponse{a.Signal, recommend}
		crashPoint("simswap.before_commit")
		return claim.finish(ctx, tx, out, nil)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
