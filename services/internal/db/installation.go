package db

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The administrator's statements about keys.

func asAdmin(ctx context.Context, admin *pgxpool.Config, fn func(pgx.Tx) error) error {
	conn, err := pgx.ConnectConfig(ctx, admin.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	return pgx.BeginFunc(ctx, conn, fn)
}

// Installed says whether this database already belongs to an installation: it has a record of a master secret, or
// tenant keys that were hashed under one.
func Installed(ctx context.Context, admin *pgxpool.Config) (installed bool, err error) {
	err = asAdmin(ctx, admin, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tg.installation) OR EXISTS (SELECT 1 FROM tg.api_keys)`).
			Scan(&installed)
	})
	return installed, err
}

// Belongs records the master secret's fingerprint the first time, and refuses another one afterwards.
func Belongs(ctx context.Context, admin *pgxpool.Config, fingerprint []byte) error {
	return asAdmin(ctx, admin, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO tg.installation (fingerprint) VALUES ($1) ON CONFLICT DO NOTHING",
			fingerprint); err != nil {
			return err
		}
		var known []byte
		if err := tx.QueryRow(ctx, "SELECT fingerprint FROM tg.installation").Scan(&known); err != nil {
			return err
		}
		if !bytes.Equal(known, fingerprint) {
			return errors.New("this database belongs to another master secret than the key file holds: " +
				"put back the key directory that goes with it, or recreate the database")
		}
		return nil
	})
}

// Revoked names the key sets the database holds as revoked.
func Revoked(ctx context.Context, admin *pgxpool.Config) (ids []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = asAdmin(ctx, admin, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT key_set FROM tg.revoked_key_sets")
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	return ids, err
}

// RecordKeyChange writes the audit event of a key command, and the revocation itself for keys.revoke. A change is
// named by id: recording it again, as after a lost answer of the commit, adds nothing.
func RecordKeyChange(ctx context.Context, admin *pgxpool.Config, id, action, keySet string, changed time.Time) error {
	return asAdmin(ctx, admin, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('telcoguard-key-record'))"); err != nil {
			return err
		}
		if action == "keys.revoke" {
			if _, err := tx.Exec(ctx, "INSERT INTO tg.revoked_key_sets (key_set) VALUES ($1) ON CONFLICT DO NOTHING",
				keySet); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO tg.audit_events (tenant_id, actor_type, actor_id, action, target_id, detail)
			SELECT '*','admin',session_user,$1,$2,jsonb_build_object('change_id', $3::text, 'changed_at', $4::timestamptz)
			WHERE NOT EXISTS (SELECT 1 FROM tg.audit_events WHERE tenant_id='*' AND target_id=$2
			                  AND detail->>'change_id' = $3)`, action, keySet, id, changed.UTC())
		return err
	})
}
