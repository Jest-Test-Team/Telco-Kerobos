package db_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/counters"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// A phase 3 database (schema 1) that holds a send in every state is upgraded: nothing is held or rewritten by the
// migrations, and the new sweeper settles what an old copy left unfinished.
func TestUpgradeFromPhaseThree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cfg := testenv.Empty(t)
	admin, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	run := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	run(db.Schema + `
		RESET ROLE;
		CREATE TABLE public.tg_schema_migrations (version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
		INSERT INTO public.tg_schema_migrations (version) VALUES (1);`)
	run(`INSERT INTO tg.tenants (tenant_id, name) VALUES ('ten_' || repeat('a', 32), 'old');
		INSERT INTO tg.audiences SELECT tenant_id, 'routekit' FROM tg.tenants;
		INSERT INTO tg.policies (tenant_id, purpose, version, allowed_methods)
			SELECT tenant_id, 'login', 1, '{sms_otp}' FROM tg.tenants;
		INSERT INTO tg.subscribers (tenant_id, has_verification) SELECT tenant_id, true FROM tg.tenants;
		-- one verification per send, each old enough for the sweeper
		INSERT INTO tg.verifications (tenant_id, verification_id, subscriber_id, purpose, audience, status, policy_version,
			session_binding, initiator_ref, end_user_ip_hmac, txn_id, txn_digest, txn_expires_at, phone_masked,
			provider_mode, support_reference, expires_at)
		SELECT s.tenant_id, 'vrf_' || lpad(n::text, 32, '0'), s.subscriber_id, 'login', 'routekit', 'code_available', 1,
			'b', 'i', ''::bytea, 't', 'd', tg.clock() + interval '1 hour', 'x', 'mock', 'TG-' || n, tg.clock() + interval '1 hour'
		FROM tg.subscribers s, generate_series(1, 6) n;
		INSERT INTO tg.code_sends (tenant_id, verification_id, channel, adapter_id, code_model, code_hmac, state,
			created_at, code_expires_at)
		SELECT v.tenant_id, v.verification_id, 'sms', 'mock-primary', 'telcoguard', ''::bytea,
			(ARRAY['pending','sending','accepted','rejected','not_sent','ambiguous'])[right(v.verification_id, 1)::int],
			tg.clock() - interval '1 minute', tg.clock() + interval '4 minutes'
		FROM tg.verifications v`)

	if err := db.Migrate(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	pools, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pools.Close)
	dir := t.TempDir() // phase 3 had no mark: it is written before the first count
	s, err := counters.Step(ctx, pools.Worker, dir)
	if mark, markErr := counters.ReadMark(dir); markErr != nil || mark != s.Mark {
		t.Fatal(mark, markErr)
	}
	if err != nil || s.Detected != "" || s.HoldUntil != nil {
		t.Fatal("an upgrade trusts what is there:", s, err)
	}
	svc := &core.Service{DB: pools, Log: slog.New(slog.DiscardHandler)}
	if err := svc.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var states string
	if err := admin.QueryRow(ctx, `SELECT string_agg(state, ' ' ORDER BY verification_id) FROM tg.code_sends`).Scan(&states); err != nil {
		t.Fatal(err)
	}
	// never tried becomes not sent, in flight becomes unknown, the rest stays
	if states != "not_sent ambiguous accepted rejected not_sent ambiguous" {
		t.Fatal(states)
	}
}
