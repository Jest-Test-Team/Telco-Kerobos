// Package relying is the demo relying service of docs/architecture.md 4.4. The
// payment it makes is pretend.
package relying

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"demo-relying/internal/evidence"
	"demo-relying/internal/telcoguard"
)

const (
	Notice         = "PRETEND PAYMENT: this is a demonstration. No money moves."
	purpose        = "transaction"
	actionLifetime = 30 * time.Minute
)

// Outcome states.
const (
	StatePaid        = "paid"         // pretend payment made by this call
	StateAlreadyPaid = "already_paid" // made earlier; nothing done now
	StateWaiting     = "waiting"      // verification not finished; nothing done
	StateNotPaid     = "not_paid"     // a check failed or could not be answered
	StateDropped     = "dropped"      // start again with a new payment
)

type OfflineResult struct {
	Ran    bool   `json:"ran"`
	Passed bool   `json:"passed"`
	Step   int    `json:"failed_step,omitempty"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type OnlineResult struct {
	Called          bool     `json:"called"`
	Answered        bool     `json:"answered"`
	Passed          bool     `json:"passed"`
	Reasons         []string `json:"reasons,omitempty"`
	SignatureStatus string   `json:"signature_status,omitempty"`
	ExpiryStatus    string   `json:"expiry_status,omitempty"`
	Error           string   `json:"error,omitempty"`
}

type Outcome struct {
	Notice  string        `json:"notice"`
	TxnID   string        `json:"txn_id"`
	State   string        `json:"state"`
	Paid    bool          `json:"pretend_payment_done"`
	Message string        `json:"message"`
	Offline OfflineResult `json:"offline_check"`
	Online  OnlineResult  `json:"online_verify"`
}

type Service struct {
	Pool     *pgxpool.Pool
	Client   *telcoguard.Client
	Verifier *evidence.Verifier

	Issuer, TenantID, Audience string
	AcceptMock                 bool

	// OnPay is the pretend action. It runs inside the transaction that
	// consumes the nonce; an error undoes both.
	OnPay func(ctx context.Context, a *Action) error

	RetryPause time.Duration // between evidence requests answered 503

	mu    sync.Mutex
	locks map[string]*txnLock
}

type txnLock struct {
	sync.Mutex
	users int
}

// lock lets one finish at a time work on a payment, so that concurrent requests
// do not supersede each other's evidence. The database, not this lock, is what
// keeps the payment from happening twice.
func (s *Service) lock(txnID string) (unlock func()) {
	s.mu.Lock()
	if s.locks == nil {
		s.locks = map[string]*txnLock{}
	}
	l := s.locks[txnID]
	if l == nil {
		l = &txnLock{}
		s.locks[txnID] = l
	}
	l.users++
	s.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		s.mu.Lock()
		if l.users--; l.users == 0 {
			delete(s.locks, txnID)
		}
		s.mu.Unlock()
	}
}

var (
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	payeeRe    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	vrfRe      = regexp.MustCompile(`^vrf_[0-9a-f]{32}$`)
)

var errInput = errors.New("invalid input")

// Begin records a pending pretend payment.
func (s *Service) Begin(ctx context.Context, amountMinor int64, currency, payee string) (*Action, error) {
	if amountMinor <= 0 || amountMinor > 1_000_000_000_000 || !currencyRe.MatchString(currency) || !payeeRe.MatchString(payee) {
		return nil, fmt.Errorf("%w: amount_minor must be positive, currency three capitals, payee a short reference", errInput)
	}
	a := &Action{
		TxnID: "txn_" + rand.Text(), AmountMinor: amountMinor, Currency: currency, Payee: payee,
		Purpose: purpose, ExpiresAt: time.Now().Add(actionLifetime).UTC().Truncate(time.Second),
	}
	var err error
	if a.Digest, err = a.digest(); err != nil {
		return nil, err
	}
	_, err = s.Pool.Exec(ctx, `INSERT INTO pending_actions
		(txn_id, amount_minor, currency, payee, digest, purpose, expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		a.TxnID, a.AmountMinor, a.Currency, a.Payee, a.Digest, a.Purpose, a.ExpiresAt)
	return a, err
}

func (s *Service) Action(ctx context.Context, txnID string) (*Action, error) {
	return loadAction(ctx, s.Pool, txnID, false)
}

func outcome(txnID, state, message string) *Outcome {
	return &Outcome{Notice: Notice, TxnID: txnID, State: state, Paid: state == StatePaid || state == StateAlreadyPaid, Message: message}
}

// record keeps the latest outcome so that both results can be shown again. The
// outcome of the call that paid is never overwritten.
func (s *Service) record(ctx context.Context, o *Outcome) *Outcome {
	b, err := json.Marshal(o)
	if err == nil {
		_, err = s.Pool.Exec(context.WithoutCancel(ctx), `UPDATE pending_actions SET last_outcome = $2
			WHERE txn_id = $1 AND (done_at IS NULL OR $3)`, o.TxnID, b, o.State == StatePaid)
	}
	if err != nil {
		slog.Error("could not record the outcome", "txn_id", o.TxnID, "error", err)
	}
	return o
}

func (s *Service) drop(ctx context.Context, txnID, reason string) *Outcome {
	_, err := s.Pool.Exec(context.WithoutCancel(ctx), `UPDATE pending_actions SET dropped_at = now(), drop_reason = $2
		WHERE txn_id = $1 AND done_at IS NULL AND dropped_at IS NULL`, txnID, reason)
	if err != nil {
		slog.Error("could not drop the payment", "txn_id", txnID, "error", err)
	}
	return outcome(txnID, StateDropped, "Nothing was paid: "+reason+". Start again with a new payment.")
}

// closed reports the outcome for a payment that can no longer change, or nil.
func closed(a *Action) *Outcome {
	switch {
	case a.DoneAt != nil:
		o := outcome(a.TxnID, StateAlreadyPaid, "The pretend payment was already made; nothing was done now.")
		if a.LastOutcome != nil {
			o.Offline, o.Online = a.LastOutcome.Offline, a.LastOutcome.Online
		}
		return o
	case a.DroppedAt != nil:
		return outcome(a.TxnID, StateDropped, "Nothing was paid: "+a.DropReason+". Start again with a new payment.")
	}
	return nil
}

// Finish gets evidence for the verification and, if both checks pass, makes the
// pretend payment once.
func (s *Service) Finish(ctx context.Context, txnID, verificationID string) (*Outcome, error) {
	if !vrfRe.MatchString(verificationID) {
		return nil, fmt.Errorf("%w: verification_id has the wrong form", errInput)
	}
	defer s.lock(txnID)()

	a, err := s.Action(ctx, txnID)
	if err != nil {
		return nil, err
	}
	if o := closed(a); o != nil {
		return o, nil
	}
	if !time.Now().Before(a.ExpiresAt) {
		return s.record(ctx, s.drop(ctx, txnID, "the payment expired")), nil
	}

	res, err := s.Client.Result(ctx, verificationID)
	if err != nil {
		return s.record(ctx, outcome(txnID, StateNotPaid, "Nothing was paid: the verification result could not be read ("+err.Error()+").")), nil
	}
	if res.VerificationID != verificationID || res.Audience != s.Audience || res.Purpose != a.Purpose {
		return s.record(ctx, outcome(txnID, StateNotPaid, "Nothing was paid: that verification is not for this service and purpose.")), nil
	}
	switch res.Status {
	case "denied", "failed", "expired", "unavailable":
		return s.record(ctx, s.drop(ctx, txnID, "the verification ended "+res.Status)), nil
	case "verified", "approved":
		if res.Decision != "allow" {
			return s.record(ctx, outcome(txnID, StateNotPaid, "Nothing was paid: the decision is not allow.")), nil
		}
	default:
		return s.record(ctx, outcome(txnID, StateWaiting, "The verification is "+res.Status+"; nothing was issued. Ask again later.")), nil
	}

	// A fresh nonce for every evidence request; the previous one is forgotten.
	nonce := rand.Text()
	tag, err := s.Pool.Exec(ctx, `UPDATE pending_actions SET verification_id = $2, nonce = $3
		WHERE txn_id = $1 AND done_at IS NULL AND dropped_at IS NULL`, txnID, verificationID, nonce)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return outcome(txnID, StateNotPaid, "Nothing was paid: the payment changed while it was being checked."), nil
	}

	token, err := s.issue(ctx, a, verificationID, nonce, res.Evidence.CollectBy)
	if err != nil {
		var apiErr *telcoguard.APIError
		if errors.As(err, &apiErr) && slices.Contains([]string{"evidence_blocked", "observations_stale", "transaction_expired"}, apiErr.Code) {
			return s.record(ctx, s.drop(ctx, txnID, "TelcoGuard refused evidence ("+apiErr.Code+")")), nil
		}
		return s.record(ctx, outcome(txnID, StateNotPaid, "Nothing was paid: no evidence was issued ("+err.Error()+").")), nil
	}
	return s.Settle(ctx, txnID, verificationID, nonce, token)
}

// issue retries the identical request while TelcoGuard answers 503, a few times
// and never past collect_by; the person can ask again later.
func (s *Service) issue(ctx context.Context, a *Action, verificationID, nonce, collectBy string) (json.RawMessage, error) {
	key := telcoguard.NewIdempotencyKey()
	deadline, _ := time.Parse(time.RFC3339, collectBy)
	for try := 1; ; try++ {
		token, err := s.Client.IssueEvidence(ctx, verificationID, key, nonce,
			telcoguard.Transaction{ID: a.TxnID, Digest: a.Digest})
		var apiErr *telcoguard.APIError
		if err == nil || try == 3 || !errors.As(err, &apiErr) || apiErr.Status != 503 ||
			(!deadline.IsZero() && !time.Now().Add(s.RetryPause).Before(deadline)) {
			return token, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.RetryPause):
		}
	}
}

// Settle checks one token both ways and, in one database transaction with the
// pretend action, consumes the nonce. The token is checked against this
// service's records, never against values read from the token.
func (s *Service) Settle(ctx context.Context, txnID, verificationID, nonce string, token json.RawMessage) (*Outcome, error) {
	// A caller that goes away must not stop the commit after online verify has
	// consumed the token.
	ctx = context.WithoutCancel(ctx)

	a, err := s.Action(ctx, txnID)
	if err != nil {
		return nil, err
	}
	if o := closed(a); o != nil {
		return o, nil
	}
	digest, err := a.digest()
	if err != nil {
		return nil, err
	}

	var offline OfflineResult
	claims, failure := s.Verifier.Verify(ctx, token, evidence.Expected{
		Issuer: s.Issuer, TenantID: s.TenantID, Audience: s.Audience,
		Purpose: a.Purpose, TxnID: a.TxnID, TxnDigest: digest,
		Nonce: a.Nonce, VerificationID: a.VerificationID,
	})
	if failure != nil {
		offline = OfflineResult{Ran: true, Step: failure.Step, Reason: failure.Reason, Detail: failure.Detail}
	} else {
		offline = OfflineResult{Ran: true, Passed: true}
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	a, err = loadAction(ctx, tx, txnID, true)
	if err != nil {
		return nil, err
	}
	if o := closed(a); o != nil {
		return o, nil
	}
	notPaid := func(online OnlineResult, message string) *Outcome {
		tx.Rollback(ctx)
		o := outcome(txnID, StateNotPaid, "Nothing was paid: "+message)
		o.Offline, o.Online = offline, online
		return o
	}
	if a.Nonce != nonce || a.VerificationID != verificationID {
		return s.record(ctx, notPaid(OnlineResult{}, "a newer evidence request replaced this one.")), nil
	}

	accepted := []string{"production"}
	if s.AcceptMock {
		accepted = []string{"mock"}
	}
	online := OnlineResult{Called: true}
	verdict, err := s.Client.Verify(ctx, telcoguard.VerifyRequest{
		Evidence: token, Audience: s.Audience, Purpose: a.Purpose,
		Transaction: telcoguard.Transaction{ID: a.TxnID, Digest: digest},
		Nonce:       a.Nonce, AcceptedEnvironments: accepted,
	})
	if err != nil {
		online.Error = err.Error()
		return s.record(ctx, notPaid(online, "online verify gave no answer.")), nil
	}
	online.Answered, online.Passed = true, verdict.Passed()
	online.Reasons, online.SignatureStatus, online.ExpiryStatus = verdict.Reasons, verdict.SignatureStatus, verdict.ExpiryStatus

	if !offline.Passed || !online.Passed {
		o := notPaid(online, "both checks must pass.")
		if slices.Contains(online.Reasons, "evidence_blocked") {
			d := s.drop(ctx, txnID, "TelcoGuard blocked the evidence")
			d.Offline, d.Online = offline, online
			return s.record(ctx, d), nil
		}
		return s.record(ctx, o), nil
	}

	if err := s.consume(ctx, tx, a, claims.Jti); err != nil {
		slog.Error("pretend payment not committed", "txn_id", txnID, "error", err)
		return s.record(ctx, notPaid(online, "the payment could not be committed. Online verify has used this evidence; verify again.")), nil
	}
	o := outcome(txnID, StatePaid, "Pretend payment made. No money moved.")
	o.Offline, o.Online = offline, online
	return s.record(ctx, o), nil
}

// consume is step 11 of evidence spec section 4.
func (s *Service) consume(ctx context.Context, tx pgx.Tx, a *Action, jti string) error {
	tag, err := tx.Exec(ctx, `UPDATE pending_actions SET nonce_used_at = now(), done_at = now()
		WHERE txn_id = $1 AND nonce = $2 AND nonce_used_at IS NULL AND done_at IS NULL
		AND dropped_at IS NULL AND expires_at > now()`, a.TxnID, a.Nonce)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("the nonce is used or the payment is no longer pending")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO used_jti (jti, txn_id, used_at) VALUES ($1, $2, now())`, jti, a.TxnID); err != nil {
		return fmt.Errorf("recording jti: %w", err)
	}
	if s.OnPay != nil {
		if err := s.OnPay(ctx, a); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
