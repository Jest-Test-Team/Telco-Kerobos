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
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	StateUnknown     = "unknown"      // the payment could not be read; it may or may not be paid
)

// Status of each check, as shown.
const (
	CheckNotRun       = "not run"
	CheckPassed       = "passed"
	CheckRefused      = "refused"
	CheckNotCompleted = "not completed" // offline: the keys could not be obtained
	CheckNotAsked     = "not asked"     // online verify was not called
	CheckNoAnswer     = "no answer"
)

// keyTries is how often the offline check is tried while the keys cannot be
// fetched (evidence spec 4.3).
const keyTries = 3

type OfflineResult struct {
	Status string `json:"status"`
	Ran    bool   `json:"ran"`
	Passed bool   `json:"passed"`
	Step   int    `json:"failed_step,omitempty"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type OnlineResult struct {
	Status          string   `json:"status"`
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

// MarshalJSON leaves pretend_payment_done out when the state is unknown: false
// would say that nothing was paid.
func (o Outcome) MarshalJSON() ([]byte, error) {
	type plain Outcome
	v := struct {
		plain
		Paid *bool `json:"pretend_payment_done,omitempty"`
	}{plain: plain(o)}
	if o.State != StateUnknown {
		v.Paid = &o.Paid
	}
	return json.Marshal(v)
}

type Service struct {
	Pool *pgxpool.Pool
	// Locks holds only the per-payment locks. It is a pool of its own, so that
	// attempts holding a lock never wait for each other's connections.
	Locks    *pgxpool.Pool
	Client   *telcoguard.Client
	Verifier *evidence.Verifier

	Issuer, TenantID, Audience string

	// OnPay is the pretend action. It runs inside the transaction that
	// consumes the nonce; an error undoes both.
	OnPay func(ctx context.Context, a *Action) error

	RetryPause    time.Duration // between evidence requests answered 503
	KeyRetryPause time.Duration // between tries to fetch the keys; 1 s if zero

	// LockLease is how long PostgreSQL lets a copy that says nothing keep a
	// lock; 90 s if zero, longer than any attempt takes. LockWait is how long
	// finish waits for another attempt; 30 s if zero.
	LockLease, LockWait time.Duration

	// FinishWait is the overall limit for one Finish; 45 s if zero, so the
	// answer is written before the 60 s HTTP WriteTimeout. DBWait is the limit
	// for one database call that Finish makes; 5 s if zero.
	FinishWait, DBWait time.Duration
}

const (
	defaultLockLease  = 90 * time.Second
	defaultLockWait   = 30 * time.Second
	lockPoll          = 50 * time.Millisecond
	currentReadWait   = 5 * time.Second
	dbCallWait        = 5 * time.Second
	unlockWait        = 5 * time.Second
	defaultFinishWait = 45 * time.Second
)

type finishDeadlineKey struct{}

func (s *Service) finishWait() time.Duration {
	if s.FinishWait > 0 {
		return s.FinishWait
	}
	return defaultFinishWait
}

func (s *Service) dbWait() time.Duration {
	if s.DBWait > 0 {
		return s.DBWait
	}
	return dbCallWait
}

// dbCtx bounds one database call. independent keeps the call running if the
// caller goes away, which writes already did, and still applies a deadline.
func (s *Service) dbCtx(ctx context.Context, wait time.Duration, independent bool) (context.Context, context.CancelFunc) {
	base := ctx
	if independent {
		base = context.WithoutCancel(ctx)
	}
	if t, ok := ctx.Value(finishDeadlineKey{}).(time.Time); ok {
		if remain := time.Until(t); remain < wait {
			wait = remain
		}
	}
	if wait <= 0 {
		wait = time.Millisecond
	}
	return context.WithTimeout(base, wait)
}

// localFailure is a definite no that this process already knows, such as a
// failed pretend action or a nonce that the update did not take.
type localFailure struct{ err error }

func (e localFailure) Error() string { return e.err.Error() }
func (e localFailure) Unwrap() error { return e.err }

func localDefinite(err error) bool {
	var local localFailure
	// errNotFound is a definite answer: the database answered, and there is no
	// such payment. It is not an unknown write or read.
	return errors.As(err, &local) || errors.Is(err, errNonceUsed) || errors.Is(err, errNotFound)
}

func postgresError(err error) (*pgconn.PgError, bool) {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || len(pgErr.Code) < 2 {
		return nil, false
	}
	return pgErr, true
}

// unanswered is the rule for statements before the commit, and for reads. A
// PostgreSQL error that leaves the connection usable is a definite no, because
// nothing is committed without the commit. A missing payment is a definite
// answer. Classes 08, 53, 57, 58 and XX, and code 40003, stay unknown, as does
// every error PostgreSQL did not report.
func unanswered(err error) bool {
	if err == nil {
		return false
	}
	if localDefinite(err) {
		return false
	}
	pgErr, ok := postgresError(err)
	if !ok {
		return true
	}
	switch pgErr.Code[:2] {
	case "08", "53", "57", "58", "XX":
		return true
	}
	return pgErr.Code == "40003"
}

// unansweredCommit is the rule after a commit was sent. A definite no is only
// SQLSTATE class 23, or class 40 without 40003. Every other PostgreSQL error
// is unknown, as is every error PostgreSQL did not report.
func unansweredCommit(err error) bool {
	if err == nil {
		return false
	}
	if localDefinite(err) {
		return false
	}
	pgErr, ok := postgresError(err)
	if !ok {
		return true
	}
	if pgErr.Code[:2] == "23" {
		return false
	}
	return pgErr.Code[:2] != "40" || pgErr.Code == "40003"
}

// commitFailure is an error from Commit, after the commit was sent.
type commitFailure struct{ err error }

func (e commitFailure) Error() string { return e.err.Error() }
func (e commitFailure) Unwrap() error { return e.err }

func unknownRead(txnID string) *Outcome {
	return outcome(txnID, StateUnknown, "The outcome is unknown: the payment could not be read. Read the payment again before starting another.")
}

func unknownWrite(txnID string) *Outcome {
	return outcome(txnID, StateUnknown, "The outcome is unknown: a database write did not answer. Read the payment again before starting another.")
}

// leased makes PostgreSQL end tx, and so free its locks, if this copy stops
// talking to it.
func (s *Service) leased(ctx context.Context, tx pgx.Tx) error {
	lease := s.LockLease
	if lease == 0 {
		lease = defaultLockLease
	}
	_, err := tx.Exec(ctx, `SELECT set_config('idle_in_transaction_session_timeout', $1, true)`,
		strconv.FormatInt(lease.Milliseconds(), 10))
	return err
}

var errBusy = errors.New("another finish attempt for this payment is still running")

// lock lets one finish attempt at a time work on a payment, across all copies of
// the service, so that they do not replace each other's evidence. It is an
// advisory lock held by an otherwise idle transaction: a copy that exits loses
// it with its connection, and one that hangs loses it after the lease. The
// conditional updates in consume, not this lock, are what keep the payment from
// happening twice.
func (s *Service) lock(ctx context.Context, txnID string) (unlock func(), err error) {
	wait := s.LockWait
	if wait == 0 {
		wait = defaultLockWait
	}
	waiting, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		tx, got, err := s.tryLock(waiting, txnID)
		if got {
			return func() {
				done, cancel := s.dbCtx(ctx, unlockWait, true)
				defer cancel()
				_ = tx.Rollback(done) // fails only if the lock is already gone
			}, nil
		}
		if err == nil {
			select {
			case <-waiting.Done():
			case <-time.After(lockPoll):
				continue
			}
		}
		if ctx.Err() == nil && waiting.Err() != nil {
			return nil, errBusy
		}
		if err == nil {
			err = ctx.Err()
		}
		return nil, err
	}
}

// tryLock does not wait in the database, so a waiting attempt holds no
// connection between tries.
func (s *Service) tryLock(ctx context.Context, txnID string) (pgx.Tx, bool, error) {
	tx, err := s.Locks.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	var got bool
	if err = s.leased(ctx, tx); err == nil {
		err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, txnID).Scan(&got)
	}
	if err != nil || !got {
		rb, cancel := s.dbCtx(ctx, unlockWait, true)
		_ = tx.Rollback(rb)
		cancel()
		return nil, false, err
	}
	return tx, true, nil
}

var (
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	payeeRe    = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	vrfRe      = regexp.MustCompile(`^vrf_[0-9a-f]{32}$`)
)

var (
	errInput     = errors.New("invalid input")
	errNonceUsed = errors.New("the nonce is used or the payment is no longer pending")
)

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
	return &Outcome{Notice: Notice, TxnID: txnID, State: state, Paid: state == StatePaid || state == StateAlreadyPaid, Message: message,
		Offline: OfflineResult{Status: CheckNotRun}, Online: OnlineResult{Status: CheckNotAsked}}
}

// record keeps the latest outcome so that both results can be shown again, and
// returns what to answer. The outcome of the call that paid is never
// overwritten. An outcome that paid nothing is stored only while the payment is
// still as the outcome says; if no row changes, another attempt has moved the
// payment on, and its real state is the answer.
func (s *Service) record(ctx context.Context, o *Outcome) *Outcome {
	if o.State == StateUnknown {
		return o
	}
	var tag pgconn.CommandTag
	b, err := json.Marshal(o)
	if err == nil {
		write, cancel := s.dbCtx(ctx, s.dbWait(), true)
		tag, err = s.Pool.Exec(write, `UPDATE pending_actions SET last_outcome = $2
			WHERE txn_id = $1 AND ($3 OR (done_at IS NULL AND (dropped_at IS NULL OR $4)))`,
			o.TxnID, b, o.State == StatePaid, o.State == StateDropped)
		cancel()
	}
	if err != nil {
		slog.Error("could not record the outcome", "txn_id", o.TxnID, "error", err)
	}
	if o.State == StatePaid {
		return o
	}
	if err == nil && tag.RowsAffected() == 1 {
		return o
	}
	if unanswered(err) {
		u := unknownWrite(o.TxnID)
		u.Offline, u.Online = o.Offline, o.Online
		return u
	}
	return s.current(ctx, o)
}

// current checks an outcome that paid nothing against the stored payment. It
// returns the stored state if the payment is closed otherwise than o says, o if
// it is not, and an unknown outcome if the payment cannot be read.
// The read is independent of the caller's cancellation and has its own time
// limit, so a silent database connection cannot hold the answer past the HTTP
// write timeout. Lock wait plus this read stays well below that 60 s limit.
func (s *Service) current(ctx context.Context, o *Outcome) *Outcome {
	read, cancel := s.dbCtx(ctx, currentReadWait, true)
	defer cancel()
	a, err := s.Action(read, o.TxnID)
	if err != nil {
		slog.Error("could not read the payment", "txn_id", o.TxnID, "error", err)
		u := outcome(o.TxnID, StateUnknown, "The outcome is unknown: the payment could not be read. Read the payment again before starting another.")
		u.Offline, u.Online = o.Offline, o.Online
		return u
	}
	if c := closed(a); c != nil && c.State != o.State {
		return c
	}
	return o
}

func (s *Service) drop(ctx context.Context, txnID, reason string) *Outcome {
	write, cancel := s.dbCtx(ctx, s.dbWait(), true)
	tag, err := s.Pool.Exec(write, `UPDATE pending_actions SET dropped_at = now(), drop_reason = $2
		WHERE txn_id = $1 AND done_at IS NULL AND dropped_at IS NULL`, txnID, reason)
	cancel()
	if err != nil {
		slog.Error("could not drop the payment", "txn_id", txnID, "error", err)
	}
	if err == nil && tag.RowsAffected() == 1 {
		return outcome(txnID, StateDropped, "Nothing was paid: "+reason+". Start again with a new payment.")
	}
	if unanswered(err) {
		return unknownWrite(txnID)
	}
	// Paid or dropped by another attempt, or the update failed.
	return s.current(ctx, outcome(txnID, StateNotPaid, "Nothing was paid: "+reason+", but the payment could not be marked dropped. Ask again."))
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

var errConflict = errors.New("another verification is already stored for this payment")

// closedError refuses a change to a payment that can no longer change. It
// counts as errConflict.
type closedError string

func (e closedError) Error() string        { return string(e) }
func (e closedError) Is(target error) bool { return target == errConflict }

// SetVerification stores the verification made for a payment, when it is
// created. It is stored once, and Finish accepts no other (architecture 4.4):
// a result does not say which transaction it belongs to.
func (s *Service) SetVerification(ctx context.Context, txnID, verificationID string) error {
	if !vrfRe.MatchString(verificationID) {
		return fmt.Errorf("%w: verification_id has the wrong form", errInput)
	}
	tag, err := s.Pool.Exec(ctx, `UPDATE pending_actions SET verification_id = $2
		WHERE txn_id = $1 AND done_at IS NULL AND dropped_at IS NULL
		AND (verification_id IS NULL OR verification_id = $2)`, txnID, verificationID)
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	a, err := s.Action(ctx, txnID)
	switch {
	case err != nil:
		return err
	case a.DoneAt != nil:
		return closedError("the pretend payment was already made")
	case a.DroppedAt != nil:
		return closedError("the payment was dropped")
	}
	return errConflict
}

// Finish gets evidence for the payment's verification and, if the offline check
// and then online verify pass, makes the pretend payment once.
func (s *Service) Finish(ctx context.Context, txnID, verificationID string) (*Outcome, error) {
	if !vrfRe.MatchString(verificationID) {
		return nil, fmt.Errorf("%w: verification_id has the wrong form", errInput)
	}
	limit := s.finishWait()
	deadline := time.Now().Add(limit)
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, limit)
	defer cancel()
	ctx = context.WithValue(ctx, finishDeadlineKey{}, deadline)

	unlock, err := s.lock(ctx, txnID)
	if errors.Is(err, errBusy) {
		// Not recorded: the running attempt's outcome is the one to keep.
		// The lock may still be held after that attempt has already paid or
		// dropped the payment, so the stored state is read before answering.
		busy := outcome(txnID, StateNotPaid, "Nothing was paid by this request: another attempt is still running. Ask again.")
		return s.current(ctx, busy), nil
	}
	if err != nil {
		return nil, err
	}
	defer unlock()

	read, stop := s.dbCtx(ctx, s.dbWait(), false)
	a, err := s.Action(read, txnID)
	stop()
	if err != nil {
		if unanswered(err) {
			return unknownRead(txnID), nil
		}
		return nil, err
	}
	if o := closed(a); o != nil {
		return o, nil
	}
	// Refused without touching the record: the caller named something else.
	if a.VerificationID != verificationID {
		return outcome(txnID, StateNotPaid, "Nothing was paid: that is not the verification stored for this payment."), nil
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
	write, stopWrite := s.dbCtx(ctx, s.dbWait(), false)
	tag, err := s.Pool.Exec(write, `UPDATE pending_actions SET nonce = $3
		WHERE txn_id = $1 AND verification_id = $2 AND done_at IS NULL AND dropped_at IS NULL`, txnID, verificationID, nonce)
	stopWrite()
	if err != nil {
		slog.Error("could not store the nonce", "txn_id", txnID, "error", err)
		if unanswered(err) {
			return unknownWrite(txnID), nil
		}
		return s.current(ctx, outcome(txnID, StateNotPaid, "Nothing was paid: the evidence request could not be stored. Ask again.")), nil
	}
	if tag.RowsAffected() != 1 {
		return s.current(ctx, outcome(txnID, StateNotPaid, "Nothing was paid: the payment changed while it was being checked.")), nil
	}

	token, err := s.issue(ctx, a, verificationID, nonce, res.Evidence.CollectBy)
	if err != nil {
		var apiErr *telcoguard.APIError
		if errors.As(err, &apiErr) && slices.Contains([]string{"evidence_blocked", "evidence_not_available", "observations_stale", "transaction_expired"}, apiErr.Code) {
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

// checkOffline runs the offline check, and tries again while the keys cannot be
// obtained and the evidence is still valid.
func (s *Service) checkOffline(ctx context.Context, token json.RawMessage, want evidence.Expected) (*evidence.Claims, OfflineResult) {
	pause := s.KeyRetryPause
	if pause == 0 {
		pause = time.Second
	}
	until := evidence.UnverifiedExpiry(token)
	for try := 1; ; try++ {
		claims, f := s.Verifier.Verify(ctx, token, want)
		switch {
		case f == nil:
			return claims, OfflineResult{Status: CheckPassed, Ran: true, Passed: true}
		case !f.Incomplete:
			return nil, OfflineResult{Status: CheckRefused, Ran: true, Step: f.Step, Reason: f.Reason, Detail: f.Detail}
		case try == keyTries || !time.Now().Add(pause).Before(until):
			return nil, OfflineResult{Status: CheckNotCompleted, Ran: true, Step: f.Step, Detail: f.Detail}
		}
		time.Sleep(pause)
	}
}

// Settle checks one token offline and, only if that passes, with online verify,
// then consumes the nonce in one database transaction with the pretend action.
// The token is checked against this service's records, never against values
// read from the token.
func (s *Service) Settle(ctx context.Context, txnID, verificationID, nonce string, token json.RawMessage) (*Outcome, error) {
	// A caller that goes away must not stop the commit after online verify has
	// consumed the token. The finish deadline is kept, so settle still ends
	// before the HTTP write timeout.
	ctx = context.WithoutCancel(ctx)
	if t, ok := ctx.Value(finishDeadlineKey{}).(time.Time); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, t)
		defer cancel()
	}

	read, stop := s.dbCtx(ctx, s.dbWait(), true)
	a, err := s.Action(read, txnID)
	stop()
	if err != nil {
		if unanswered(err) {
			return unknownRead(txnID), nil
		}
		return nil, err
	}
	if o := closed(a); o != nil {
		return o, nil
	}
	digest, err := a.digest()
	if err != nil {
		return nil, err
	}

	claims, offline := s.checkOffline(ctx, token, evidence.Expected{
		Issuer: s.Issuer, TenantID: s.TenantID, Audience: s.Audience,
		Purpose: a.Purpose, TxnID: a.TxnID, TxnDigest: digest,
		Nonce: a.Nonce, VerificationID: a.VerificationID,
	})
	// Online verify uses the evidence up, and its answer could not turn an
	// offline refusal into a payment, so it is not asked.
	if !offline.Passed {
		message := "Nothing was paid: the offline check refused the evidence."
		if offline.Status == CheckNotCompleted {
			message = "Nothing was paid: the offline check could not be completed. Ask again later for new evidence."
		}
		o := outcome(txnID, StateNotPaid, message)
		o.Offline = offline
		return s.record(ctx, o), nil
	}

	begin, stopBegin := s.dbCtx(ctx, s.dbWait(), true)
	tx, err := s.Pool.Begin(begin)
	stopBegin()
	if err != nil {
		if unanswered(err) {
			u := unknownWrite(txnID)
			u.Offline = offline
			return u, nil
		}
		return nil, err
	}
	defer func() {
		rb, cancel := s.dbCtx(ctx, s.dbWait(), true)
		_ = tx.Rollback(rb)
		cancel()
	}()
	lease, stopLease := s.dbCtx(ctx, s.dbWait(), true)
	err = s.leased(lease, tx)
	stopLease()
	if err != nil {
		if unanswered(err) {
			u := unknownWrite(txnID)
			u.Offline = offline
			return u, nil
		}
		return nil, err
	}

	load, stopLoad := s.dbCtx(ctx, s.dbWait(), true)
	a, err = loadAction(load, tx, txnID, true)
	stopLoad()
	if err != nil {
		if unanswered(err) {
			u := unknownRead(txnID)
			u.Offline = offline
			return u, nil
		}
		return nil, err
	}
	if o := closed(a); o != nil {
		return o, nil
	}
	notPaid := func(online OnlineResult, message string) *Outcome {
		rb, cancel := s.dbCtx(ctx, s.dbWait(), true)
		_ = tx.Rollback(rb)
		cancel()
		o := outcome(txnID, StateNotPaid, "Nothing was paid: "+message)
		o.Offline, o.Online = offline, online
		return o
	}
	if a.Nonce != nonce || a.VerificationID != verificationID {
		return s.record(ctx, notPaid(OnlineResult{Status: CheckNotAsked}, "a newer evidence request replaced this one.")), nil
	}

	online := OnlineResult{Status: CheckNoAnswer, Called: true}
	verdict, err := s.Client.Verify(ctx, telcoguard.VerifyRequest{
		Evidence: token, Audience: s.Audience, Purpose: a.Purpose,
		Transaction: telcoguard.Transaction{ID: a.TxnID, Digest: digest},
		Nonce:       a.Nonce, AcceptedEnvironments: s.Verifier.Accepted,
	})
	if err != nil {
		online.Error = err.Error()
		return s.record(ctx, notPaid(online, "online verify gave no answer.")), nil
	}
	online.Answered, online.Passed = true, verdict.Passed()
	online.Status = CheckRefused
	if online.Passed {
		online.Status = CheckPassed
	}
	online.Reasons, online.SignatureStatus, online.ExpiryStatus = verdict.Reasons, verdict.SignatureStatus, verdict.ExpiryStatus

	if !online.Passed {
		o := notPaid(online, "online verify refused the evidence.")
		if slices.Contains(online.Reasons, "evidence_blocked") {
			d := s.drop(ctx, txnID, "TelcoGuard blocked the evidence")
			if d.State != StateAlreadyPaid { // which shows the checks of the call that paid
				d.Offline, d.Online = offline, online
			}
			return s.record(ctx, d), nil
		}
		return s.record(ctx, o), nil
	}

	if err := s.consume(ctx, tx, a, claims.Jti); err != nil {
		slog.Error("pretend payment not committed", "txn_id", txnID, "error", err)
		unknown := unanswered(err)
		var committed commitFailure
		if errors.As(err, &committed) {
			unknown = unansweredCommit(err)
		}
		if unknown {
			u := unknownWrite(txnID)
			u.Offline, u.Online = offline, online
			return u, nil
		}
		return s.record(ctx, notPaid(online, "the payment could not be committed. Online verify has used this evidence; verify again.")), nil
	}
	o := outcome(txnID, StatePaid, "Pretend payment made. No money moved.")
	o.Offline, o.Online = offline, online
	return s.record(ctx, o), nil
}

// consume is step 11 of evidence spec section 4.
func (s *Service) consume(ctx context.Context, tx pgx.Tx, a *Action, jti string) error {
	write, cancel := s.dbCtx(ctx, s.dbWait(), true)
	tag, err := tx.Exec(write, `UPDATE pending_actions SET nonce_used_at = now(), done_at = now()
		WHERE txn_id = $1 AND nonce = $2 AND nonce_used_at IS NULL AND done_at IS NULL
		AND dropped_at IS NULL AND expires_at > now()`, a.TxnID, a.Nonce)
	cancel()
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errNonceUsed
	}
	insert, stopInsert := s.dbCtx(ctx, s.dbWait(), true)
	_, err = tx.Exec(insert, `INSERT INTO used_jti (jti, txn_id, used_at) VALUES ($1, $2, now())`, jti, a.TxnID)
	stopInsert()
	if err != nil {
		return fmt.Errorf("recording jti: %w", err)
	}
	if s.OnPay != nil {
		if err := s.OnPay(ctx, a); err != nil {
			return localFailure{err}
		}
	}
	commit, stopCommit := s.dbCtx(ctx, s.dbWait(), true)
	err = tx.Commit(commit)
	stopCommit()
	if err != nil {
		return commitFailure{err}
	}
	return nil
}
