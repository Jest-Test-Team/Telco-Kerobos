package relying

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"demo-relying/internal/evidence"
)

// The two tables of architecture 4.4: pending actions and used jti values.
const schema = `
CREATE TABLE IF NOT EXISTS pending_actions (
	txn_id          text PRIMARY KEY,
	amount_minor    bigint NOT NULL CHECK (amount_minor > 0),
	currency        text NOT NULL,
	payee           text NOT NULL,
	digest          text NOT NULL,
	purpose         text NOT NULL,
	expires_at      timestamptz NOT NULL,
	verification_id text,
	nonce           text,
	nonce_used_at   timestamptz,
	done_at         timestamptz,
	dropped_at      timestamptz,
	drop_reason     text,
	last_outcome    jsonb
);
CREATE TABLE IF NOT EXISTS used_jti (
	jti     text PRIMARY KEY,
	txn_id  text NOT NULL REFERENCES pending_actions,
	used_at timestamptz NOT NULL
);`

var errNotFound = errors.New("no such payment")

type Action struct {
	TxnID, Currency, Payee, Digest, Purpose string
	AmountMinor                             int64
	ExpiresAt                               time.Time
	VerificationID, Nonce                   string
	DoneAt, DroppedAt                       *time.Time
	DropReason                              string
	LastOutcome                             *Outcome
}

// digest recomputes txn_digest from what is to be paid.
func (a *Action) digest() (string, error) {
	return evidence.TransactionDigest(a.TxnID, a.Purpose, strconv.FormatInt(a.AmountMinor, 10), a.Currency, a.Payee)
}

// OpenStore connects and creates the tables if they are missing.
func OpenStore(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, schema); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func loadAction(ctx context.Context, q querier, txnID string, lock bool) (*Action, error) {
	sql := `SELECT txn_id, amount_minor, currency, payee, digest, purpose, expires_at,
		coalesce(verification_id,''), coalesce(nonce,''), done_at, dropped_at, coalesce(drop_reason,''), last_outcome
		FROM pending_actions WHERE txn_id = $1`
	if lock {
		sql += " FOR UPDATE"
	}
	var a Action
	var last []byte
	err := q.QueryRow(ctx, sql, txnID).Scan(&a.TxnID, &a.AmountMinor, &a.Currency, &a.Payee, &a.Digest, &a.Purpose,
		&a.ExpiresAt, &a.VerificationID, &a.Nonce, &a.DoneAt, &a.DroppedAt, &a.DropReason, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	if last != nil {
		if err := json.Unmarshal(last, &a.LastOutcome); err != nil {
			return nil, err
		}
	}
	return &a, nil
}
