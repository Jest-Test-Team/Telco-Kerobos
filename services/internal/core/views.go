package core

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

type NetworkCheckView struct {
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
}

type CodeView struct {
	Channel           string    `json:"channel"`
	Delivery          string    `json:"delivery"`
	Length            int       `json:"length"`
	ExpiresAt         time.Time `json:"expires_at"`
	ResendAvailableAt time.Time `json:"resend_available_at"`
	AttemptsRemaining int       `json:"attempts_remaining"`
}

// View is safe to show to the person verifying: no risk signals.
type View struct {
	VerificationID     string           `json:"verification_id"`
	Status             string           `json:"status"`
	NextActions        []string         `json:"next_actions"`
	PhoneMasked        string           `json:"phone_masked"`
	Method             *string          `json:"method"`
	NetworkCheck       NetworkCheckView `json:"network_check"`
	Code               *CodeView        `json:"code,omitempty"`
	ExpiresAt          time.Time        `json:"expires_at"`
	ServerTime         time.Time        `json:"server_time"`
	CompletedAt        *time.Time       `json:"completed_at,omitempty"`
	RestartAvailableAt *time.Time       `json:"restart_available_at,omitempty"`
	ExpiredReason      string           `json:"expired_reason,omitempty"`
	SupportReference   string           `json:"support_reference"`
	ProviderMode       string           `json:"provider_mode"`
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func (s *Service) view(ctx context.Context, tx pgx.Tx, tenant, id string) (*View, error) {
	v, err := load(ctx, tx, tenant, id, false)
	if err != nil {
		return nil, err
	}
	at, err := now(ctx, tx)
	if err != nil {
		return nil, err
	}
	v.expire(at)
	out := &View{VerificationID: v.ID, Status: v.Status, NextActions: []string{}, PhoneMasked: v.PhoneMasked,
		Method: v.Method, NetworkCheck: NetworkCheckView{v.Network.Result, v.Network.Reason},
		ExpiresAt: v.Expires.UTC(), ServerTime: at, SupportReference: v.Reference, ProviderMode: v.Mode}
	if v.review != nil {
		out.ExpiresAt = v.review.ExpiresAt.UTC()
	}
	if v.Status != "manual_review" {
		out.CompletedAt = utc(v.Completed)
	}
	if v.Status == "failed" {
		out.RestartAvailableAt = utc(v.RestartAt)
	}
	if v.Status == "expired" {
		out.ExpiredReason = "verification_timeout"
		if deref(v.Source) == "review_timeout" {
			out.ExpiredReason = "review_timeout"
		}
	}
	switch v.Status {
	case "denied", "failed", "expired", "unavailable":
		out.NextActions = []string{"restart"}
	case "code_available":
		for _, c := range []string{"sms", "voice"} {
			if slices.Contains(v.Methods, channelMethod[c]) {
				out.NextActions = append(out.NextActions, "send_"+c)
			}
		}
		out.NextActions = append(out.NextActions, "restart")
	case "code_sent":
		code := &CodeView{Length: 6}
		var state string
		var failed int
		var created time.Time
		err := tx.QueryRow(ctx, `SELECT channel, state, code_expires_at, created_at, failed_attempts FROM tg.code_sends
			WHERE tenant_id=$1 AND verification_id=$2 AND superseded_at IS NULL AND consumed_at IS NULL
			AND state IN ('accepted','ambiguous','rejected')`, tenant, id).
			Scan(&code.Channel, &state, &code.ExpiresAt, &created, &failed)
		if errors.Is(err, pgx.ErrNoRows) {
			out.NextActions = []string{"restart"}
			break
		}
		if err != nil {
			return nil, err
		}
		code.Delivery = "accepted"
		if state == "ambiguous" {
			code.Delivery = "unknown"
		}
		code.ExpiresAt, code.ResendAvailableAt = code.ExpiresAt.UTC(), created.Add(numberResend).UTC()
		code.AttemptsRemaining = 5 - failed
		out.Code = code
		if code.ExpiresAt.After(at) {
			out.NextActions = append(out.NextActions, "submit_code")
		}
		if v.SendCount < maxSends {
			out.NextActions = append(out.NextActions, "resend_code")
			for _, c := range []string{"sms", "voice"} {
				if c != code.Channel && slices.Contains(v.Methods, channelMethod[c]) {
					out.NextActions = append(out.NextActions, "send_"+c)
				}
			}
		}
		out.NextActions = append(out.NextActions, "restart")
	}
	return out, nil
}

// Get is the browser-safe view for page reloads.
func (s *Service) Get(ctx context.Context, p Principal, id, binding string) (view *View, err error) {
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		if _, err := owned(ctx, tx, p.TenantID, id, binding, false); err != nil {
			return err
		}
		view, err = s.view(ctx, tx, p.TenantID, id)
		return err
	})
	return view, err
}

type ReviewView struct {
	State     string     `json:"state"`
	ExpiresAt time.Time  `json:"expires_at"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
}

type EvidenceMeta struct {
	State           string     `json:"state"`
	NotIssuedReason string     `json:"not_issued_reason,omitempty"`
	CollectBy       *time.Time `json:"collect_by,omitempty"`
	IssuedAt        *time.Time `json:"issued_at,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	Audience        string     `json:"audience,omitempty"`
	Purpose         string     `json:"purpose,omitempty"`
	CryptoProfile   string     `json:"crypto_profile,omitempty"`
	Possession      string     `json:"possession,omitempty"`
	DecisionSource  string     `json:"decision_source,omitempty"`
	ConsumedAt      *time.Time `json:"consumed_at,omitempty"`
	BlockedAt       *time.Time `json:"blocked_at,omitempty"`
}

// ResultView is for the relying service only.
type ResultView struct {
	VerificationID   string           `json:"verification_id"`
	Status           string           `json:"status"`
	Purpose          string           `json:"purpose"`
	Audience         string           `json:"audience"`
	PhoneMasked      string           `json:"phone_masked"`
	Method           *string          `json:"method"`
	Possession       string           `json:"possession"`
	NetworkCheck     NetworkCheckView `json:"network_check"`
	SystemDecision   *string          `json:"system_decision"`
	Decision         *string          `json:"decision"`
	DecisionSource   *string          `json:"decision_source"`
	DecisionReasons  []string         `json:"decision_reasons"`
	Signals          evidence.Signals `json:"signals"`
	Review           *ReviewView      `json:"review,omitempty"`
	PolicyVersion    int              `json:"policy_version"`
	CreatedAt        time.Time        `json:"created_at"`
	CompletedAt      *time.Time       `json:"completed_at,omitempty"`
	SupportReference string           `json:"support_reference"`
	ProviderMode     string           `json:"provider_mode"`
	Evidence         EvidenceMeta     `json:"evidence"`
}

func (s *Service) Result(ctx context.Context, p Principal, id string) (out *ResultView, err error) {
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		v, err := load(ctx, tx, p.TenantID, id, false)
		if err != nil {
			return err
		}
		if err := p.audience(v.Audience); err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		v.expire(at)
		out = &ResultView{VerificationID: v.ID, Status: v.Status, Purpose: v.Purpose, Audience: v.Audience,
			PhoneMasked: v.PhoneMasked, Method: v.Method, Possession: v.Possession,
			NetworkCheck: NetworkCheckView{v.Network.Result, v.Network.Reason}, SystemDecision: v.SystemDecision,
			Decision: v.Decision, DecisionSource: v.Source, DecisionReasons: v.Reasons, Signals: v.Signals,
			PolicyVersion: v.PolicyVersion, CreatedAt: v.Created.UTC(), SupportReference: v.Reference,
			ProviderMode: v.Mode}
		if v.Status != "manual_review" {
			out.CompletedAt = utc(v.Completed)
		}
		if r := v.review; r != nil {
			out.Review = &ReviewView{r.State, r.ExpiresAt.UTC(), utc(r.DecidedAt)}
		}
		out.Evidence, err = evidenceMeta(ctx, tx, v, at)
		return err
	})
	return out, err
}

func evidenceMeta(ctx context.Context, tx pgx.Tx, v *verification, at time.Time) (EvidenceMeta, error) {
	var count int
	var consumed *time.Time
	if err := tx.QueryRow(ctx, `SELECT count(*), max(consumed_at) FROM tg.evidence_issues
		WHERE tenant_id=$1 AND verification_id=$2`, v.Tenant, v.ID).Scan(&count, &consumed); err != nil {
		return EvidenceMeta{}, err
	}
	m := EvidenceMeta{State: "not_issued", ConsumedAt: utc(consumed)}
	if count > 0 {
		var issued, expires time.Time
		if err := tx.QueryRow(ctx, `SELECT issued_at, expires_at FROM tg.evidence_issues WHERE tenant_id=$1
			AND verification_id=$2 AND superseded_at IS NULL`, v.Tenant, v.ID).Scan(&issued, &expires); err != nil {
			return m, err
		}
		m.State, m.IssuedAt, m.ExpiresAt = "valid", utc(&issued), utc(&expires)
		if !at.Before(expires) {
			m.State = "expired"
		}
		m.Audience, m.Purpose, m.CryptoProfile, m.Possession = v.Audience, v.Purpose, evidence.Profile, "verified"
		m.DecisionSource = deref(v.Source)
		if m.DecisionSource != "manual_review" {
			m.DecisionSource = "policy"
		}
	}
	if v.BlockedAt != nil {
		m.State, m.BlockedAt = "blocked", utc(v.BlockedAt)
		return m, nil
	}
	allowed := deref(v.Decision) == "allow"
	if count == 0 {
		switch {
		case v.inProgress():
			m.NotIssuedReason = "in_progress"
		case v.Status == "manual_review":
			m.NotIssuedReason = "awaiting_review"
		case v.review != nil && v.review.State == "rejected":
			m.NotIssuedReason = "rejected_by_review"
		case !allowed:
			m.NotIssuedReason = "decision_not_allow"
		default:
			m.NotIssuedReason = "not_requested"
		}
	}
	if allowed && consumed == nil && count < 3 && v.CollectBy != nil && v.CollectBy.After(at) &&
		!slices.Contains([]string{"denied", "expired"}, v.Status) {
		m.CollectBy = utc(v.CollectBy)
	}
	return m, nil
}
