package core

import (
	"context"
	"crypto/hmac"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Authorize decides whether a caller may see an operation's answer. It takes no idempotency key and writes nothing.
type Authorize func(context.Context) error

// ScopeSuffices is for operations on no existing object: the key and its scope, checked before this, decide.
func ScopeSuffices(context.Context) error { return nil }

// MayUse is the check for sending and submitting a code: the caller's tenant and the browser session that started it.
func (s *Service) MayUse(p Principal, id, binding string) Authorize {
	return func(ctx context.Context) error {
		return s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
			_, err := owned(ctx, tx, p.TenantID, id, binding, false)
			return err
		})
	}
}

// MayIssue is the check for issuing evidence: the caller's tenant and the verification's audience.
func (s *Service) MayIssue(p Principal, id string) Authorize {
	return func(ctx context.Context) error {
		return s.tx(ctx, p.TenantID, func(tx pgx.Tx) error {
			v, err := load(ctx, tx, p.TenantID, id, false)
			if err != nil {
				return err
			}
			return p.audience(v.Audience)
		})
	}
}

// lease is how long a key stays with the attempt that claimed it. After it, a retry takes the key over.
const lease = 30 * time.Second

// Claim is one attempt's hold on an idempotency key. The operation writes what it did and its answer under the
// key in the same transaction as the effect, and only while the key is still its own: an attempt that was
// overtaken commits nothing. A nil Claim is an operation without a key.
//
// What this gives after a crash (postgres.md §5.6): nothing was committed, so the retry starts afresh; or the
// answer was committed with the effect, so the retry replays it; or ref names what was made, and the operation
// carries on from there without making it again.
type Claim struct {
	s                      *Service
	tenant, operation, key string
	owner, made            string
	render                 Render
}

// Render turns what an operation returned into the status and body that are answered and stored.
type Render func(v any, err error) (status int, body []byte)

type claimKey struct{}

func claimFrom(ctx context.Context) *Claim {
	c, _ := ctx.Value(claimKey{}).(*Claim)
	return c
}

func (c *Claim) ref() string {
	if c == nil {
		return ""
	}
	return c.made
}

// set writes to the claim's row if this attempt still holds it, and fails the transaction if it does not.
func (c *Claim) set(ctx context.Context, tx pgx.Tx, assign string, args ...any) error {
	tag, err := tx.Exec(ctx, "UPDATE tg.idempotency SET "+assign+` WHERE tenant_id=$1 AND operation=$2 AND idem_key=$3
		AND state='in_progress' AND owner=$4`, append([]any{c.tenant, c.operation, c.key, c.owner}, args...)...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return Fail(409, "idempotency_in_progress")
	}
	return nil
}

// mark records what the transaction made.
func (c *Claim) mark(ctx context.Context, tx pgx.Tx, ref string) error {
	if c == nil {
		return nil
	}
	return c.set(ctx, tx, "ref=$5", ref)
}

// stored says whether an answer is kept under its key: 401, 403, 404, 429 and 5xx are not.
func stored(status int) bool {
	return status < 500 && status != 429 && status != 401 && status != 403 && status != 404
}

func (c *Claim) associated() string { return c.tenant + "/" + c.operation + "/" + c.key }

// finish stores the answer in the transaction that did the work.
func (c *Claim) finish(ctx context.Context, tx pgx.Tx, v any, problem error) error {
	if c == nil || c.render == nil {
		return nil
	}
	status, body := c.render(v, problem)
	if !stored(status) {
		return nil
	}
	return c.set(ctx, tx, "state='done', http_status=$5, body_ciphertext=$6", status,
		c.s.Keys.Seal("body", body, c.associated()))
}

// Idempotent runs an operation once per tenant, operation and key, and replays its stored answer. Keys are shared
// by a tenant's API keys, so authorize runs first: a refused caller neither claims the key nor learns of it.
// 401, 403, 404, 429 and 5xx answers are not stored. run must always return an answer.
func (s *Service) Idempotent(ctx context.Context, tenant, operation, key string, fingerprint []byte,
	authorize Authorize, run func() (int, []byte)) (status int, body []byte, replayed bool, err error) {
	return s.Once(ctx, tenant, operation, key, fingerprint, authorize, nil,
		func(context.Context) (int, []byte) { return run() })
}

// Once is Idempotent for an operation that commits its answer itself: render lets it, and ctx carries the claim.
func (s *Service) Once(ctx context.Context, tenant, operation, key string, fingerprint []byte, authorize Authorize,
	render Render, run func(context.Context) (int, []byte)) (status int, body []byte, replayed bool, err error) {
	if err := authorize(ctx); err != nil {
		return 0, nil, false, err
	}
	claim := &Claim{s: s, tenant: tenant, operation: operation, key: key, owner: randomHex(16), render: render}
	claimed := false
	for attempt := 0; attempt < 2 && !claimed; attempt++ {
		var expired, lapsed bool
		var saved, same []byte
		var state string
		var code *int
		var made *string
		err = s.tx(ctx, tenant, func(tx pgx.Tx) error {
			claimed = false
			read := func() error {
				return tx.QueryRow(ctx, `SELECT fingerprint, state, http_status, body_ciphertext, expires_at <= tg.clock(),
					locked_until <= tg.clock() FROM tg.idempotency WHERE tenant_id=$1 AND operation=$2 AND idem_key=$3`,
					tenant, operation, key).Scan(&same, &state, &code, &saved, &expired, &lapsed)
			}
			// Read first: inserting over a row that the running attempt is writing would wait for it to commit, and
			// a repeat is to be told at once that the first is in progress.
			err := read()
			if errors.Is(err, pgx.ErrNoRows) {
				tag, insertErr := tx.Exec(ctx, `INSERT INTO tg.idempotency (tenant_id, operation, idem_key, fingerprint, owner)
					VALUES ($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, tenant, operation, key, fingerprint, claim.owner)
				if insertErr != nil || tag.RowsAffected() == 1 {
					claimed = insertErr == nil
					return insertErr
				}
				err = read() // another claimed it just now
			}
			if err != nil || expired || !lapsed || state != "in_progress" || !hmac.Equal(same, fingerprint) {
				return err
			}
			// its attempt died: of the retries that see this, one takes it over
			err = tx.QueryRow(ctx, `UPDATE tg.idempotency SET owner=$4, locked_until=tg.clock() + make_interval(secs => $5)
				WHERE tenant_id=$1 AND operation=$2 AND idem_key=$3 AND state='in_progress' AND locked_until <= tg.clock()
				RETURNING ref`, tenant, operation, key, claim.owner, lease.Seconds()).Scan(&made)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err == nil {
				claimed = true
			}
			return err
		})
		switch {
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return 0, nil, false, err
		case claimed:
			if made != nil {
				claim.made = *made
			}
		case errors.Is(err, pgx.ErrNoRows):
		case expired:
			if _, err := s.DB.Worker.Exec(ctx, `DELETE FROM tg.idempotency WHERE tenant_id=$1 AND operation=$2
				AND idem_key=$3 AND expires_at <= tg.clock()`, tenant, operation, key); err != nil {
				return 0, nil, false, err
			}
		case !hmac.Equal(same, fingerprint):
			return 0, nil, false, Fail(422, "idempotency_mismatch")
		case state != "done" || code == nil:
			return 0, nil, false, Fail(409, "idempotency_in_progress")
		default:
			body, err = s.Keys.Open("body", saved, claim.associated())
			return *code, body, true, err
		}
	}
	if !claimed {
		return 0, nil, false, Fail(409, "idempotency_in_progress")
	}
	crashPoint("claimed")
	finished := false
	// record settles a claim whose answer the operation did not commit itself.
	record := func() error {
		ctx := context.WithoutCancel(ctx)
		return s.tx(ctx, tenant, func(tx pgx.Tx) error {
			mine := ` WHERE tenant_id=$1 AND operation=$2 AND idem_key=$3 AND state='in_progress' AND owner=$4`
			if finished && stored(status) {
				_, err := tx.Exec(ctx, "UPDATE tg.idempotency SET state='done', http_status=$5, body_ciphertext=$6"+mine,
					tenant, operation, key, claim.owner, status, s.Keys.Seal("body", body, claim.associated()))
				return err
			}
			// A key under which something was made keeps saying so, and is free for the retry to take over.
			// Deleting it would let the retry make it again.
			if _, err := tx.Exec(ctx, "UPDATE tg.idempotency SET locked_until=tg.clock()"+mine+" AND ref IS NOT NULL",
				tenant, operation, key, claim.owner); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "DELETE FROM tg.idempotency"+mine+" AND ref IS NULL", tenant, operation, key, claim.owner)
			return err
		})
	}
	defer func() {
		if !finished {
			_ = record() // a panic releases the key
		}
	}()
	status, body = run(context.WithValue(ctx, claimKey{}, claim))
	finished = true
	if err := record(); err != nil {
		s.Log.Error("idempotency record not saved; a retry takes the key over after its lease")
	}
	return status, body, false, nil
}
