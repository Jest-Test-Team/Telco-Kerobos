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
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/router"
)

const maxSends = 2 // code sends per verification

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

// cooling refuses while a wrong-code cooldown covers this verification, or its demo_scenario says so.
func cooling(ctx context.Context, tx pgx.Tx, v *verification, src sources, at time.Time, b *blocks) error {
	if v.script == "code_cooldown" {
		var first *time.Time
		if err := tx.QueryRow(ctx, `SELECT min(created_at) FROM tg.code_sends WHERE tenant_id=$1 AND verification_id=$2
			AND state <> 'not_sent'`, v.Tenant, v.ID).Scan(&first); err != nil {
			return err
		}
		if first != nil { // the simulation's cooldown: on this verification only, from its first code
			b.add("code_checks", first.Add(15*time.Minute).Sub(at))
		}
	}
	return coolings(ctx, tx, v.Tenant, v.Subscriber, src, at, b)
}

// plan is a send that every limit has let through.
type plan struct {
	operation string
	keys      sendKeys
	senders   []provider.CodeSender
	country   string
	cost      int
}

// maySend locks what a send counts and reads every limit in its way. The caller holds the subscriber row. A
// refusal is returned apart from errors, because a destination block found here has to be committed.
func (s *Service) maySend(ctx context.Context, tx pgx.Tx, v *verification, channel, number string, at time.Time) (p plan, refusal, err error) {
	p.keys = s.sendKeys(v, number)
	if err := lock(ctx, tx, v.Tenant, p.keys.keys()...); err != nil {
		return p, nil, err
	}
	var cool blocks
	if err := cooling(ctx, tx, v, p.keys.sources, at, &cool); err != nil {
		return p, nil, err
	}
	var state error
	switch {
	case v.inProgress() && !v.Expires.After(at) || v.Status == "expired":
		state = Fail(410, "verification_expired")
	case v.Status != "code_available" && v.Status != "code_sent" || !slices.Contains(v.Methods, channelMethod[channel]):
		state = Fail(409, "invalid_state")
	case v.SendCount >= maxSends:
		state = Fail(409, "send_limit_reached")
	}
	if state != nil {
		if len(cool) > 0 {
			return p, refuse(ctx, cool), nil
		}
		return p, state, nil
	}
	num, err := normalise(number, "")
	if err != nil {
		return p, nil, err
	}
	p.country = num.region
	var allowed []string
	if err := tx.QueryRow(ctx, "SELECT send_adapters FROM tg.tenants WHERE tenant_id=$1", v.Tenant).Scan(&allowed); err != nil {
		return p, nil, err
	}
	eligible := s.eligible(channel, p.country, allowed)
	ids, cost, err := s.priced(ctx, tx, channel, p.country, eligible)
	if err != nil {
		return p, nil, err
	}
	for _, sender := range eligible {
		if slices.Contains(ids, sender.ID()) {
			p.senders = append(p.senders, sender)
		}
	}
	p.cost = cost
	b, err := sendBlocks(ctx, tx, v, p.keys, at)
	if err != nil {
		return p, nil, err
	}
	b = append(cool, b...)
	if err := tx.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&p.operation); err != nil {
		return p, nil, err
	}
	if len(p.senders) > 0 {
		spend, err := spendBlocks(ctx, tx, p.operation, p.country, p.cost, false)
		if err != nil {
			return p, nil, err
		}
		b = append(b, spend...)
	}
	var held *time.Duration
	if err := tx.QueryRow(ctx, "SELECT tg.destination_block($1)", p.keys.destination.id).Scan(&held); err != nil {
		return p, nil, counters(err)
	}
	if held != nil {
		b.add("destination", *held)
	}
	if err := refuse(ctx, b); err != nil {
		return p, err, nil
	}
	if len(p.senders) == 0 {
		if len(eligible) == 0 {
			return p, noProvider(0), nil
		}
		return p, Fail(422, "unsupported_number"), nil // no known price
	}
	return p, nil, nil
}

// Send makes a new code and asks a provider to deliver it, after a fresh enough SIM swap check.
func (s *Service) Send(ctx context.Context, p Principal, id, binding string, r SendRequest) (*View, error) {
	if channelMethod[r.Channel] == "" || r.Locale != nil && *r.Locale != "en" && *r.Locale != "zh-Hant-TW" {
		return nil, invalid("channel or locale")
	}
	claim := claimFrom(ctx)
	if claim.ref() != "" {
		view, again, err := s.resumeSend(ctx, p, id, claim.ref())
		if !again {
			return view, err
		}
	}
	if err := s.settleStale(ctx, p.TenantID, id); err != nil {
		return nil, err
	}
	var v *verification
	var number string
	var window int
	var recheck bool
	var refusal error
	var candidates []provider.CodeSender
	err := s.tx(ctx, p.TenantID, func(tx pgx.Tx) (err error) {
		refusal = nil
		if v, err = owned(ctx, tx, p.TenantID, id, binding, false); err != nil {
			return err
		}
		if err := lockSubscriber(ctx, tx, p.TenantID, v.Subscriber); err != nil {
			return err
		}
		if v, err = load(ctx, tx, p.TenantID, id, false); err != nil {
			return err
		}
		at, err := now(ctx, tx)
		if err != nil {
			return err
		}
		if v.Phone != nil {
			if number, err = s.number(v); err != nil {
				return err
			}
		}
		var may plan
		if may, refusal, err = s.maySend(ctx, tx, v, r.Channel, number, at); err != nil || refusal != nil {
			return err
		}
		candidates = may.senders
		o := v.Signals.SimSwap.ObservedAt
		recheck = o == nil || at.Sub(*o) > simMaxAge
		return tx.QueryRow(ctx, "SELECT sim_swap_window_hours FROM tg.tenants WHERE tenant_id=$1", p.TenantID).Scan(&window)
	})
	if err != nil {
		return nil, err
	}
	if refusal != nil {
		return nil, refusal
	}
	var sim *provider.SimSwapResult
	if recheck {
		got := s.askSimSwap(ctx, v.target(number), window, false)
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
	s.probeDue(ctx, r.Channel, candidates)
	var slot *router.Call
	defer func() {
		if slot != nil {
			slot.Cancel()
		}
	}()
	var view *View // set when policy blocks the send
	var senders []provider.CodeSender
	crashPoint("send.before_reserve")
	reserved := time.Now() // the send's budget counts from before the reservation
	if !s.counting() {
		return nil, errUncounted
	}
	err = s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
		view, refusal = nil, nil
		if slot != nil { // the transaction is being run again
			slot.Cancel()
			slot = nil
		}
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
		send, no, err := s.maySend(ctx, tx, cur, r.Channel, number, at)
		if err != nil || no != nil {
			refusal = no
			return err
		}
		if answer != nil {
			cur.Signals.SimSwap = answer.Signal
		}
		if err := s.decide(ctx, tx, cur, false, false, at); err != nil {
			return err
		}
		if !cur.inProgress() {
			if view, err = s.view(ctx, tx, p.TenantID, id); err != nil {
				return err
			}
			return claim.finish(ctx, tx, view, nil)
		}
		// An adapter is picked before anything is reserved: with none free nothing is counted or charged. Only a
		// send that the limits have let through takes a slot.
		var free []provider.CodeSender
		if slot, free, err = s.firstFree(ctx, r.Channel, p.TenantID, send.senders); err != nil {
			refusal = err
			return nil
		}
		// the money, the code and what the send counts are written together, before anything is dispatched
		late, err := spendBlocks(ctx, tx, send.operation, send.country, send.cost, true)
		if err != nil {
			return err
		}
		if err := late.err(); err != nil {
			return err
		}
		lifetime := 5 * time.Minute
		if cur.script == "code_expires_quickly" {
			lifetime = 10 * time.Second
		}
		op.OperationID, senders = send.operation, free
		if _, err := tx.Exec(ctx, `INSERT INTO tg.code_sends (tenant_id, operation_id, verification_id, channel,
			adapter_id, code_model, code_hmac, code_key_version, code_expires_at)
			VALUES ($1,$2,$3,$4,$5,'telcoguard',$6,1,$7)`, p.TenantID, op.OperationID, id, r.Channel, senders[0].ID(),
			s.codeMAC(cur, op.Code), at.Add(lifetime)); err != nil {
			return err
		}
		if err := count(ctx, tx, p.TenantID, &op.OperationID, send.keys.keys()...); err != nil {
			return err
		}
		return claim.mark(ctx, tx, op.OperationID)
	})
	if err != nil {
		return nil, err
	}
	if refusal != nil || view != nil {
		return view, refusal
	}
	crashPoint("send.reserved")
	// once a send is recorded it is carried out, whatever happens to the request
	ctx = context.WithoutCancel(ctx)
	if err := s.dispatch(ctx, r.Channel, op, senders, slot, reserved); err != nil {
		return nil, err
	}
	crashPoint("send.settled")
	return s.sent(ctx, p.TenantID, id)
}

// sent answers a send that has happened.
func (s *Service) sent(ctx context.Context, tenant, id string) (view *View, err error) {
	err = s.tx(ctx, tenant, func(tx pgx.Tx) error {
		if view, err = s.view(ctx, tx, tenant, id); err != nil {
			return err
		}
		return claimFrom(ctx).finish(ctx, tx, view, nil)
	})
	return view, err
}

// resumeSend takes up a send whose attempt died. It is never dispatched again: one that was never handed to a
// provider is closed as not sent, after which the request may make a send of its own; one that may have reached
// a provider is unknown, keeps its reservation and is answered as such.
func (s *Service) resumeSend(ctx context.Context, p Principal, id, operation string) (view *View, again bool, err error) {
	var state string
	read := func() error {
		return db.InTenant(ctx, s.DB.Worker, p.TenantID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT state FROM tg.code_sends WHERE tenant_id=$1 AND operation_id=$2
				AND verification_id=$3`, p.TenantID, operation, id).Scan(&state)
		})
	}
	if err := read(); err != nil {
		return nil, false, err
	}
	op := provider.SendOp{Target: provider.Target{Tenant: p.TenantID, VerificationID: id}, OperationID: operation}
	if state == "pending" || state == "sending" {
		_, err = s.settle(ctx, op, stale(state), state)
	}
	if err == nil {
		err = read()
	}
	if err != nil {
		return nil, false, err
	}
	if state == "not_sent" {
		return nil, true, nil
	}
	view, err = s.sent(ctx, p.TenantID, id)
	return view, false, err
}

func (s *Service) codeMAC(v *verification, code string) []byte {
	return s.Keys.MAC("code", v.Tenant, v.ID, v.Subscriber, v.TxnDigest, code)
}

// One send has sendBudget from its reservation; a provider is claimed only in the first claimWithin of it, and no
// call runs past the budget. Both are below the server's write timeout.
const (
	claimWithin = 10 * time.Second
	sendBudget  = 15 * time.Second
)

// passed looks at the monotonic and at the wall clock: either may have run on while the other stood.
func passed(deadline time.Time) bool {
	now := time.Now()
	return !now.Before(deadline) || !now.Round(0).Before(deadline.Round(0))
}

// claim commits that sender is about to be called, as attempt k of the operation. No call is made without it, and
// an error, a lost answer of the commit included, means that no call may be made. refused means that nothing may be
// sent any more: the kill switch, the verification or its code are over, or the send is too old.
func (s *Service) claim(ctx context.Context, op provider.SendOp, adapter string, k int) (refused error, err error) {
	err = db.InTenant(ctx, s.DB.Worker, op.Tenant, func(tx pgx.Tx) error {
		refused = nil
		var live, killed bool
		if err := tx.QueryRow(ctx, `SELECT status IN ('code_available','code_sent') AND expires_at > tg.clock(),
			EXISTS (SELECT 1 FROM tg.budgets WHERE budget_id IN ('*', $1) AND kill_switch)
			OR NOT EXISTS (SELECT 1 FROM tg.counter_state WHERE hold_until IS NULL OR hold_until <= tg.clock())
			FROM tg.verifications WHERE tenant_id=$1 AND verification_id=$2 FOR SHARE`,
			op.Tenant, op.VerificationID).Scan(&live, &killed); err != nil {
			return err
		}
		from := "sending"
		if k == 1 {
			from = "pending"
		}
		tag, err := tx.Exec(ctx, `UPDATE tg.code_sends SET state='sending', adapter_id=$3 WHERE tenant_id=$1
			AND operation_id=$2 AND state=$4 AND created_at > tg.clock() - make_interval(secs => $5)
			AND code_expires_at > tg.clock() AND NOT EXISTS (SELECT 1 FROM tg.code_attempts a WHERE a.tenant_id=$1
			AND a.operation_id=$2 AND a.delivery='accepted')`, op.Tenant, op.OperationID, adapter, from, claimWithin.Seconds())
		if err != nil {
			return err
		}
		switch {
		case !s.counting():
			refused = errUncounted
		case killed:
			refused = errKilled
		case !live || tag.RowsAffected() != 1:
			refused = noProvider(0)
		}
		if refused != nil {
			return errRefused // nothing of this claim is kept
		}
		if k > 1 { // the one before certainly did not send
			tag, err := tx.Exec(ctx, `UPDATE tg.code_attempts SET outcome='not_sent', settled_at=tg.clock()
				WHERE tenant_id=$1 AND operation_id=$2 AND attempt=$3 AND outcome IS NULL`, op.Tenant, op.OperationID, k-1)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return errors.New("the send was taken over")
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO tg.code_attempts (tenant_id, operation_id, attempt, adapter_id)
			VALUES ($1,$2,$3,$4)`, op.Tenant, op.OperationID, k, adapter)
		return err
	})
	if errors.Is(err, errRefused) {
		err = nil
	}
	return refused, err
}

var errRefused = errors.New("claim refused")

// dispatch calls providers and records what happened. It runs as the worker role. The next provider is called
// only after the one before certainly did not send, each after a claim of its own, and none twice.
func (s *Service) dispatch(ctx context.Context, channel string, op provider.SendOp, senders []provider.CodeSender,
	slot *router.Call, reserved time.Time) error {
	defer func() { slot.Cancel() }()
	outcome := provider.NotSent
	about := s.about(op.Target)
	var wait time.Duration
	claimed := 0
	for i, sender := range senders {
		if i > 0 { // the first has its slot already
			next, err := s.acquire(ctx, sender, channelCapability[channel], op.Tenant)
			if err != nil {
				var no *router.Unavailable
				if errors.As(err, &no) && no.Open {
					wait = no.Wait
				}
				continue
			}
			slot = next
		}
		// One deadline for the attempt, fixed before the claim is asked for: whatever holds the process up after this,
		// no call starts and no byte is written once it has passed.
		deadline := time.Now().Add(s.Timeouts.Send)
		if last := reserved.Add(sendBudget); last.Before(deadline) {
			deadline = last
		}
		if passed(deadline) {
			break
		}
		refused, err := s.claim(ctx, op, sender.ID(), claimed+1)
		if err != nil {
			return err // the row stays as it is and is settled like one a crash left
		}
		if refused != nil {
			from := "sending"
			if claimed == 0 {
				from = "pending"
			}
			// the row may have been settled by somebody else, and then it is what is answered
			settled, err := s.settle(ctx, op, provider.NotSent, from)
			if err != nil || settled != provider.NotSent {
				return err
			}
			return refused
		}
		claimed++
		crashPoint(fmt.Sprintf("send.claimed%d", claimed))
		if passed(deadline) {
			outcome = provider.NotSent // claimed, but nothing of it left this process
			break
		}
		op.Attempt = claimed
		attempt, cancel := context.WithDeadline(ctx, deadline)
		outcome = s.sendThrough(attempt, sender, slot, s.Timeouts.Send, about, op)
		cancel()
		crashPoint(fmt.Sprintf("send.called%d", claimed))
		if outcome != provider.NotSent {
			break
		}
	}
	switch outcome {
	case provider.Accepted, provider.Rejected, provider.NotSent:
	default:
		outcome = provider.Ambiguous
	}
	crashPoint("send.dispatched")
	from := "sending"
	if claimed == 0 {
		from = "pending"
	}
	settled, err := s.settle(ctx, op, outcome, from)
	if err != nil {
		return err
	}
	if settled == provider.NotSent {
		return noProvider(wait)
	}
	return nil
}

// settleStale settles a send of this verification that a dead process left in flight, so that a resend does not
// run into it. It calls nobody.
func (s *Service) settleStale(ctx context.Context, tenant, id string) error {
	var op, state string
	err := db.InTenant(ctx, s.DB.Worker, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT operation_id::text, state FROM tg.code_sends WHERE tenant_id=$1
			AND verification_id=$2 AND state IN ('pending','sending') AND created_at < tg.clock() - interval '30 seconds'`,
			tenant, id).Scan(&op, &state)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.settle(ctx, provider.SendOp{Target: provider.Target{Tenant: tenant, VerificationID: id}, OperationID: op},
		stale(state), state)
	return err
}

// stale is what a send left in flight is settled as: one never claimed was never tried, any other may have been.
func stale(state string) provider.SendOutcome {
	if state == "pending" {
		return provider.NotSent
	}
	return provider.Ambiguous
}

// settle records the outcome of a send that is still in state from, and otherwise changes nothing and returns the
// state the row is in. What a provider reported while the send was in flight is applied here; the outcome as
// recorded is returned. Only an accepted, rejected or unknown send replaces the earlier code and is counted. A send
// that certainly did not happen gives back its money and what it counted.
func (s *Service) settle(ctx context.Context, op provider.SendOp, asked provider.SendOutcome, from string) (provider.SendOutcome, error) {
	var outcome provider.SendOutcome
	err := db.InTenant(ctx, s.DB.Worker, op.Tenant, func(tx pgx.Tx) error {
		outcome = asked
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM tg.verifications WHERE tenant_id=$1 AND verification_id=$2
			FOR UPDATE`, op.Tenant, op.VerificationID).Scan(&status); err != nil {
			return err
		}
		var channel string
		err := tx.QueryRow(ctx, `SELECT channel FROM tg.code_sends WHERE tenant_id=$1 AND operation_id=$2 AND state=$3
			FOR UPDATE`, op.Tenant, op.OperationID, from).Scan(&channel)
		if errors.Is(err, pgx.ErrNoRows) { // somebody else has settled it: the row says how
			return tx.QueryRow(ctx, "SELECT state FROM tg.code_sends WHERE tenant_id=$1 AND operation_id=$2",
				op.Tenant, op.OperationID).Scan(&outcome)
		}
		if err != nil {
			return err
		}
		live := status == "code_available" || status == "code_sent"
		// reports about the other attempts of this send: one that was delivered settles it, however this one ended
		var delivered *string
		if err := tx.QueryRow(ctx, `SELECT min(adapter_id) FROM tg.code_attempts WHERE tenant_id=$1 AND operation_id=$2
			AND outcome IS NOT NULL AND delivery='accepted'`, op.Tenant, op.OperationID).Scan(&delivered); err != nil {
			return err
		}
		var adapterID string
		var delivery *string
		err = tx.QueryRow(ctx, `SELECT adapter_id, delivery FROM tg.code_attempts WHERE tenant_id=$1 AND operation_id=$2
			AND outcome IS NULL`, op.Tenant, op.OperationID).Scan(&adapterID, &delivery)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		switch {
		case delivery == nil:
		case *delivery == string(provider.Accepted): // the provider says it was delivered: it is not "not sent"
			if outcome == provider.NotSent {
				if err := deliveredAfterNotSent(ctx, tx, op.Tenant, op.OperationID, adapterID); err != nil {
					return err
				}
			}
			outcome = provider.Accepted
		case outcome == provider.Ambiguous:
			outcome = provider.Rejected
		}
		attempted := outcome  // what the attempt in flight came to
		if delivered != nil { // its alarm was raised when the report came
			outcome = provider.Accepted
			if _, err := tx.Exec(ctx, `UPDATE tg.code_sends SET adapter_id=$3 WHERE tenant_id=$1 AND operation_id=$2`,
				op.Tenant, op.OperationID, *delivered); err != nil {
				return err
			}
		}
		if outcome != provider.NotSent {
			if _, err := tx.Exec(ctx, `UPDATE tg.code_sends SET superseded_at=tg.clock() WHERE tenant_id=$1
				AND verification_id=$2 AND superseded_at IS NULL AND operation_id <> $3`,
				op.Tenant, op.VerificationID, op.OperationID); err != nil {
				return err
			}
		}
		// a send that finishes after the verification did leaves no usable code
		if _, err := tx.Exec(ctx, `UPDATE tg.code_sends SET state=$3,
			superseded_at = CASE WHEN $4 THEN superseded_at ELSE coalesce(superseded_at, tg.clock()) END
			WHERE tenant_id=$1 AND operation_id=$2`, op.Tenant, op.OperationID, string(outcome), live); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE tg.code_attempts SET outcome=$3, settled_at=tg.clock() WHERE tenant_id=$1
			AND operation_id=$2 AND outcome IS NULL`, op.Tenant, op.OperationID, string(attempted)); err != nil {
			return err
		}
		// an ambiguous send keeps its reservation: it may have been charged
		spent := map[provider.SendOutcome]string{provider.Accepted: "spent", provider.Rejected: "spent",
			provider.NotSent: "released"}[outcome]
		if spent != "" {
			if _, err := tx.Exec(ctx, "UPDATE tg.spend SET state=$3 WHERE tenant_id=$1 AND operation_id=$2",
				op.Tenant, op.OperationID, spent); err != nil {
				return err
			}
		}
		if outcome == provider.NotSent {
			_, err := tx.Exec(ctx, "DELETE FROM tg.limit_events WHERE tenant_id=$1 AND ref=$2", op.Tenant, op.OperationID)
			return err
		}
		if !live {
			return nil
		}
		_, err = tx.Exec(ctx, `UPDATE tg.verifications SET status='code_sent', method=$3, send_count=send_count+1
			WHERE tenant_id=$1 AND verification_id=$2`, op.Tenant, op.VerificationID, channelMethod[channel])
		return err
	})
	return outcome, err
}
