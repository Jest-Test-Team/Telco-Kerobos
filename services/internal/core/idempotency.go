package core

import (
	"context"
	"crypto/hmac"
	"errors"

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

// Idempotent runs an operation once per tenant, operation and key, and replays its stored answer. Keys are shared
// by a tenant's API keys, so authorize runs first: a refused caller neither claims the key nor learns of it.
// 401, 403, 404, 429 and 5xx answers are not stored. run must always return an answer.
func (s *Service) Idempotent(ctx context.Context, tenant, operation, key string, fingerprint []byte,
	authorize Authorize, run func() (int, []byte)) (status int, body []byte, replayed bool, err error) {
	if err := authorize(ctx); err != nil {
		return 0, nil, false, err
	}
	associated := tenant + "/" + operation + "/" + key
	claimed := false
	for attempt := 0; attempt < 2 && !claimed; attempt++ {
		var expired bool
		var stored []byte
		var state string
		var same []byte
		var code *int
		err = s.tx(ctx, tenant, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `INSERT INTO tg.idempotency (tenant_id, operation, idem_key, fingerprint)
				VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, tenant, operation, key, fingerprint)
			if err != nil || tag.RowsAffected() == 1 {
				claimed = err == nil
				return err
			}
			return tx.QueryRow(ctx, `SELECT fingerprint, state, http_status, body_ciphertext, expires_at <= tg.clock()
				FROM tg.idempotency WHERE tenant_id=$1 AND operation=$2 AND idem_key=$3`, tenant, operation, key).
				Scan(&same, &state, &code, &stored, &expired)
		})
		switch {
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return 0, nil, false, err
		case claimed:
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
			body, err = s.Keys.Open("body", stored, associated)
			return *code, body, true, err
		}
	}
	if !claimed {
		return 0, nil, false, Fail(409, "idempotency_in_progress")
	}
	finished := false
	record := func() error {
		ctx := context.WithoutCancel(ctx)
		return s.tx(ctx, tenant, func(tx pgx.Tx) error {
			if !finished || status >= 500 || status == 429 || status == 401 || status == 403 || status == 404 {
				_, err := tx.Exec(ctx, `DELETE FROM tg.idempotency WHERE tenant_id=$1 AND operation=$2 AND idem_key=$3
					AND state='in_progress'`, tenant, operation, key)
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE tg.idempotency SET state='done', http_status=$4, body_ciphertext=$5
				WHERE tenant_id=$1 AND operation=$2 AND idem_key=$3`, tenant, operation, key, status,
				s.Keys.Seal("body", body, associated))
			return err
		})
	}
	defer func() {
		if !finished {
			_ = record() // a panic releases the key
		}
	}()
	status, body = run()
	finished = true
	if err := record(); err != nil {
		s.Log.Error("idempotency record not saved; the key stays in progress")
	}
	return status, body, false, nil
}
