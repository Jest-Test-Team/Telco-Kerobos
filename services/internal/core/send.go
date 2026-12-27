package core

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

const (
	resendWait = 60 * time.Second
	maxSends   = 2 // code sends per verification
)

type SendRequest struct {
	Channel string  `json:"channel"`
	Locale  *string `json:"locale"`
}

var channelMethod = map[string]string{"sms": "sms_otp", "voice": "voice_otp"}

// owned loads a verification and requires the browser session that started it.
func owned(ctx context.Context, tx pgx.Tx, tenant, id, binding string, lock bool) (*verification, error) {
	v, err := load(ctx, tx, tenant, id, lock)
	if err != nil {
		return nil, err
	}
	if v.SessionBinding != binding {
		return nil, Fail(404, "not_found")
	}
	return v, nil
}

// cooldown refuses while the number is cooling down after wrong codes.
func cooldown(ctx context.Context, tx pgx.Tx, v *verification, at time.Time) error {
	var until time.Time
	err := tx.QueryRow(ctx, `SELECT blocked_until FROM tg.cooldowns WHERE tenant_id=$1 AND scope='number_wrong'
		AND limit_key = uuid_send($2::uuid) AND blocked_until > tg.clock()`, v.Tenant, v.Subscriber).Scan(&until)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return rateLimited("code_checks", until.Sub(at))
}

func maySend(ctx context.Context, tx pgx.Tx, v *verification, channel string, at time.Time) error {
	if err := cooldown(ctx, tx, v, at); err != nil {
		return err
	}
	if v.inProgress() && !v.Expires.After(at) || v.Status == "expired" {
		return Fail(410, "verification_expired")
	}
	if v.Status != "code_available" && v.Status != "code_sent" || !slices.Contains(v.Methods, channelMethod[channel]) {
		return Fail(409, "invalid_state")
	}
	if v.SendCount >= maxSends {
		return Fail(409, "send_limit_reached")
	}
	var last *time.Time
	if err := tx.QueryRow(ctx, `SELECT max(created_at) FROM tg.code_sends WHERE tenant_id=$1 AND verification_id=$2
		AND state <> 'not_sent'`, v.Tenant, v.ID).Scan(&last); err != nil {
		return err
	}
	if last != nil && last.Add(resendWait).After(at) {
		return rateLimited("number", last.Add(resendWait).Sub(at))
	}
	return nil
}

// Send makes a new code and asks a provider to deliver it, after a fresh enough SIM swap check.
func (s *Service) Send(ctx context.Context, p Principal, id, binding string, r SendRequest) (*View, error) {
	if channelMethod[r.Channel] == "" || r.Locale != nil && *r.Locale != "en" && *r.Locale != "zh-Hant-TW" {
		return nil, invalid("channel or locale")
	}
	var v *verification
	var window int
	var recheck bool
	err := s.tx(ctx, p.TenantID, func(tx pgx.Tx) (err error) {
		if v, err = owned(ctx, tx, p.TenantID, id, binding, false); err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		if err := maySend(ctx, tx, v, r.Channel, at); err != nil {
			return err
		}
		o := v.Signals.SimSwap.ObservedAt
		recheck = o == nil || at.Sub(*o) > simMaxAge
		return tx.QueryRow(ctx, "SELECT sim_swap_window_hours FROM tg.tenants WHERE tenant_id=$1", p.TenantID).Scan(&window)
	})
	if err != nil {
		return nil, err
	}
	number, err := s.number(v)
	if err != nil {
		return nil, err
	}
	var sim *provider.SimSwapResult
	if recheck {
		got := s.checkSim(ctx, v.target(number), window)
		sim = &got
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return nil, err
	}
	op := provider.SendOp{Target: v.target(number), Channel: r.Channel, Code: fmt.Sprintf("%06d", n), Locale: v.Locale}
	if r.Locale != nil {
		op.Locale = *r.Locale
	}
	senders := s.Providers.Senders[r.Channel]
	if len(senders) == 0 {
		return nil, Fail(503, "provider_unavailable")
	}
	var view *View // set when policy blocks the send
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		view = nil
		if err := lockSubscriber(ctx, tx, p.TenantID, v.Subscriber); err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		var answer *simAnswer
		if sim != nil {
			a := judgeSim(*sim, window, at)
			answer = &a
			if err := remember(ctx, tx, v.Subscriber, a); err != nil {
				return err
			}
		}
		cur, err := load(ctx, tx, p.TenantID, id, true)
		if err != nil {
			return err
		}
		if err := maySend(ctx, tx, cur, r.Channel, at); err != nil {
			return err
		}
		if answer != nil {
			cur.Signals.SimSwap = answer.Signal
		}
		if err := s.decide(ctx, tx, cur, false, false, at); err != nil {
			return err
		}
		if !cur.inProgress() {
			view, err = s.view(ctx, tx, p.TenantID, id)
			return err
		}
		lifetime := 5 * time.Minute
		if cur.script == "code_expires_quickly" {
			lifetime = 10 * time.Second
		}
		return tx.QueryRow(ctx, `INSERT INTO tg.code_sends (tenant_id, verification_id, channel, adapter_id,
			code_model, code_hmac, code_key_version, code_expires_at) VALUES ($1,$2,$3,$4,'telcoguard',$5,1,$6)
			RETURNING operation_id::text`, p.TenantID, id, r.Channel, senders[0].ID(),
			s.codeMAC(cur, op.Code), at.Add(lifetime)).Scan(&op.OperationID)
	})
	if err != nil || view != nil {
		return view, err
	}
	// once a send is recorded it is carried out, whatever happens to the request
	ctx = context.WithoutCancel(ctx)
	if err := s.dispatch(ctx, op, senders); err != nil {
		return nil, err
	}
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		view, err = s.view(ctx, tx, p.TenantID, id)
		return err
	})
	return view, err
}

func (s *Service) codeMAC(v *verification, code string) []byte {
	return s.Keys.MAC("code", v.Tenant, v.ID, v.Subscriber, v.TxnDigest, code)
}

// dispatch moves the send to "sending", calls providers and records what happened. It runs as the worker role.
func (s *Service) dispatch(ctx context.Context, op provider.SendOp, senders []provider.CodeSender) error {
	tag, err := s.DB.Worker.Exec(ctx, `UPDATE tg.code_sends SET state='sending' WHERE tenant_id=$1 AND operation_id=$2
		AND state='pending'`, op.Tenant, op.OperationID)
	if err != nil || tag.RowsAffected() != 1 {
		return errors.Join(errors.New("send not claimed"), err)
	}
	outcome, used := provider.NotSent, senders[0]
	for _, sender := range senders {
		used = sender
		outcome = call(ctx, s.Timeouts.Send, func(ctx context.Context) provider.SendOutcome {
			return sender.Send(ctx, op)
		}, provider.Ambiguous)
		if outcome != provider.NotSent {
			break
		}
	}
	switch outcome {
	case provider.Accepted, provider.Rejected, provider.NotSent:
	default:
		outcome = provider.Ambiguous
	}
	if err := s.settle(ctx, op, used.ID(), outcome); err != nil {
		return err
	}
	if outcome == provider.NotSent {
		return Fail(503, "provider_unavailable")
	}
	return nil
}

// settle records a send's outcome. Only an accepted or unknown send replaces the earlier code.
func (s *Service) settle(ctx context.Context, op provider.SendOp, adapter string, outcome provider.SendOutcome) error {
	return db.InTenant(ctx, s.DB.Worker, op.Tenant, func(tx pgx.Tx) error {
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM tg.verifications WHERE tenant_id=$1 AND verification_id=$2
			FOR UPDATE`, op.Tenant, op.VerificationID).Scan(&status); err != nil {
			return err
		}
		live := status == "code_available" || status == "code_sent"
		if outcome != provider.NotSent {
			if _, err := tx.Exec(ctx, `UPDATE tg.code_sends SET superseded_at=tg.clock() WHERE tenant_id=$1
				AND verification_id=$2 AND superseded_at IS NULL AND operation_id <> $3`,
				op.Tenant, op.VerificationID, op.OperationID); err != nil {
				return err
			}
		}
		// a send that finishes after the verification did leaves no usable code
		if _, err := tx.Exec(ctx, `UPDATE tg.code_sends SET state=$3, adapter_id=$4,
			superseded_at = CASE WHEN $5 THEN superseded_at ELSE coalesce(superseded_at, tg.clock()) END
			WHERE tenant_id=$1 AND operation_id=$2`, op.Tenant, op.OperationID, string(outcome), adapter, live); err != nil {
			return err
		}
		if outcome == provider.NotSent || !live {
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE tg.verifications SET status='code_sent', method=$3, send_count=send_count+1
			WHERE tenant_id=$1 AND verification_id=$2`, op.Tenant, op.VerificationID, channelMethod[op.Channel])
		return err
	})
}
