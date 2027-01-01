# TelcoGuard v1 Postgres design

Status: design draft. Companion to `docs/api/openapi.yaml` (contract) and `docs/architecture.md`.
The schema in section 2 is the exact text loaded and tested; see section 11 for what was and was not run.

## 1. Rules

- One database, PostgreSQL 17. It holds state, the outbox, rate limits and idempotency. No Redis or broker.
- The service never connects as the owner. Service roles: `tg_app` (API requests, row-level security),
  `tg_worker` (dispatcher and sweeper, across tenants), `tg_archiver` (reads audit). `tg_admin` is for the
  administrator CLI only and no service holds its credential. `tg_owner` runs migrations. A login role does not
  inherit the right to bypass row-level security, so set `ALTER ROLE <login> SET role = 'tg_worker'` (and the
  same for archiver and admin).
- Phone numbers are never stored in clear. A subscriber is found by a keyed per-tenant HMAC of the E.164 number.
- Time limits use database time, so replicas agree.
- Every state change that must not happen twice is one transaction with a row lock or a conditional update.
- Money is integer minor units.

Transactions run at the default `READ COMMITTED` level. Lock order for every writer:
**subscriber row → verification rows → review case → tenant review lock**. A step may be skipped, never taken
out of order. After the subscriber row come the advisory locks of the sources a limit counts (one per key, taken
in key order), then verification rows. Spend locks the global budget row, then the tenant's, after any of these.

## 2. Schema

```sql
-- TelcoGuard v1 schema, PostgreSQL 17. A superuser runs the roles; tg_owner owns every object.
-- Roles are cluster-wide: a second database, or two migrations at once, must not fail on them.
DO $$
DECLARE r text[];
BEGIN
  FOREACH r SLICE 1 IN ARRAY ARRAY[
    ['tg_owner',    'NOLOGIN'],            -- migrations only; the service never connects as this
    ['tg_app',      'NOLOGIN'],            -- API requests; row-level security applies
    ['tg_worker',   'NOLOGIN BYPASSRLS'],  -- dispatcher and sweeper, across tenants
    ['tg_archiver', 'NOLOGIN BYPASSRLS'],  -- reads audit for export
    ['tg_admin',    'NOLOGIN BYPASSRLS']]  -- administrator CLI only; no service holds it
  LOOP
    BEGIN
      EXECUTE format('CREATE ROLE %I %s', r[1], r[2]);
    EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
    END;
  END LOOP;
END $$;

DO $$ BEGIN EXECUTE format('GRANT CREATE ON DATABASE %I TO tg_owner', current_database()); END $$;
SET ROLE tg_owner;

CREATE SCHEMA tg;
CREATE SCHEMA mock;  -- only deployed where providers are simulated
SET search_path = tg;

-- Every time limit reads this one function. Tests replace its body to control time; no service role can.
CREATE FUNCTION clock() RETURNS timestamptz LANGUAGE sql VOLATILE AS $$ SELECT clock_timestamp() $$;

CREATE FUNCTION current_tenant() RETURNS text LANGUAGE sql STABLE AS
  $$ SELECT nullif(current_setting('app.tenant_id', true), '') $$;

CREATE TABLE tenants (
  tenant_id      text PRIMARY KEY CHECK (tenant_id ~ '^ten_[0-9a-f]{32}$'),
  name           text NOT NULL,
  max_pending_reviews int NOT NULL DEFAULT 20 CHECK (max_pending_reviews >= 0),
  sim_swap_window_hours int NOT NULL DEFAULT 240 CHECK (sim_swap_window_hours BETWEEN 1 AND 2400),
  -- automatic destination velocity block (starting values, untested)
  velocity_min_sends int NOT NULL DEFAULT 50 CHECK (velocity_min_sends > 0),
  velocity_min_completion_percent int NOT NULL DEFAULT 10 CHECK (velocity_min_completion_percent BETWEEN 0 AND 100),
  velocity_rise_floor int NOT NULL DEFAULT 100 CHECK (velocity_rise_floor > 0),
  velocity_rise_factor int NOT NULL DEFAULT 5 CHECK (velocity_rise_factor > 0),
  disabled_at    timestamptz,
  created_at     timestamptz NOT NULL DEFAULT clock()
);

CREATE TABLE api_keys (
  key_id      text PRIMARY KEY,
  tenant_id   text NOT NULL REFERENCES tenants,
  secret_hmac bytea NOT NULL,
  scopes      text[] NOT NULL,
  audiences   text[] NOT NULL DEFAULT '{}',
  created_at  timestamptz NOT NULL DEFAULT clock(),
  revoked_at  timestamptz
);

CREATE TABLE audiences (
  tenant_id text NOT NULL REFERENCES tenants,
  audience  text NOT NULL,
  PRIMARY KEY (tenant_id, audience)
);

CREATE TABLE policies (
  tenant_id         text NOT NULL REFERENCES tenants,
  purpose           text NOT NULL,
  version           int  NOT NULL,
  required_signals  text[] NOT NULL DEFAULT '{sim_swap}',
  unknown_outcome   text NOT NULL DEFAULT 'manual_review' CHECK (unknown_outcome IN ('manual_review','deny')),
  mismatch_outcome  text NOT NULL DEFAULT 'manual_review' CHECK (mismatch_outcome IN ('manual_review','deny')),
  allowed_methods   text[] NOT NULL,
  allowed_countries text[] NOT NULL DEFAULT '{}',
  PRIMARY KEY (tenant_id, purpose, version)
);

CREATE TABLE subscribers (
  tenant_id            text NOT NULL REFERENCES tenants,
  subscriber_id        uuid NOT NULL DEFAULT gen_random_uuid(),
  -- remembered SIM swap detection; times only, never the number
  sim_swap_swapped_at    timestamptz,  -- newest swap date from retrieve-date, when any is known
  sim_swap_dated_at      timestamptz,  -- latest observation that carried a date
  sim_swap_undated_since timestamptz,  -- first detection, used only while no date is known
  sim_swap_observed_at   timestamptz,  -- latest detection, by the time the provider observed it
  sim_swap_cleared_at    timestamptz,  -- latest clean result covering the window, to order late results
  sim_swap_until         timestamptz,  -- coalesce(swapped_at, undated_since) + tenant window
  has_verification     boolean NOT NULL DEFAULT false,  -- false: standalone checks only, kept 25 h
  created_at           timestamptz NOT NULL DEFAULT clock(),
  last_seen_at         timestamptz NOT NULL DEFAULT clock(),
  PRIMARY KEY (tenant_id, subscriber_id)
);

CREATE TABLE subscriber_lookups (
  tenant_id     text NOT NULL,
  key_version   int  NOT NULL,
  number_hmac   bytea NOT NULL CHECK (octet_length(number_hmac) = 32),
  subscriber_id uuid NOT NULL,
  PRIMARY KEY (tenant_id, key_version, number_hmac),
  FOREIGN KEY (tenant_id, subscriber_id) REFERENCES subscribers ON DELETE CASCADE
);

CREATE TABLE pairwise_subjects (
  tenant_id     text NOT NULL,
  subscriber_id uuid NOT NULL,
  audience      text NOT NULL,
  sub           text NOT NULL UNIQUE,
  PRIMARY KEY (tenant_id, subscriber_id, audience),
  FOREIGN KEY (tenant_id, subscriber_id) REFERENCES subscribers ON DELETE CASCADE
);

CREATE TABLE verifications (
  tenant_id        text NOT NULL,
  verification_id  text NOT NULL CHECK (verification_id ~ '^vrf_[0-9a-f]{32}$'),
  subscriber_id    uuid NOT NULL,
  purpose          text NOT NULL,
  audience         text NOT NULL,
  status           text NOT NULL CHECK (status IN ('checking_network','code_available','code_sent','verified',
                     'approved','manual_review','denied','failed','expired','unavailable')),
  method           text CHECK (method IN ('number_verification','sms_otp','voice_otp')),
  methods          text[] NOT NULL DEFAULT '{}',  -- what the start request allowed
  locale           text NOT NULL DEFAULT 'en' CHECK (locale IN ('en','zh-Hant-TW')),
  restart_available_at timestamptz,  -- set when this verification's own wrong guess started a cooldown
  possession       text NOT NULL DEFAULT 'pending' CHECK (possession IN ('pending','verified','not_verified')),
  sim_swap_state   text NOT NULL DEFAULT 'not_checked'
                     CHECK (sim_swap_state IN ('detected','not_detected','not_checked','unavailable')),
  signals          jsonb NOT NULL DEFAULT '{}',
  network_check    jsonb NOT NULL DEFAULT '{}',
  system_decision  text CHECK (system_decision IN ('allow','step_up','manual_review','deny')),
  decision         text CHECK (decision IN ('allow','step_up','manual_review','deny')),
  decision_source  text CHECK (decision_source IN ('policy','manual_review','review_timeout')),
  decision_reasons text[] NOT NULL DEFAULT '{}',
  policy_version   int NOT NULL,
  session_binding  text NOT NULL,
  initiator_ref    text NOT NULL,
  end_user_ip_hmac bytea NOT NULL,   -- keyed hash of the address given at start (IPv6: of its /64)
  end_user_ref     text,
  txn_id           text NOT NULL,
  txn_digest       text NOT NULL,
  txn_expires_at   timestamptz NOT NULL,
  oldest_observed_at timestamptz,  -- oldest provider observation behind the decision
  phone_masked     text NOT NULL,
  phone_ciphertext bytea,          -- only while a send may still be needed
  phone_key_version int,
  provider_mode    text NOT NULL CHECK (provider_mode IN ('mock','production')),
  send_count       smallint NOT NULL DEFAULT 0 CHECK (send_count BETWEEN 0 AND 2),
  support_reference text NOT NULL,
  created_at       timestamptz NOT NULL DEFAULT clock(),
  expires_at       timestamptz NOT NULL,
  completed_at     timestamptz,
  collect_by       timestamptz,
  evidence_blocked_at timestamptz,
  PRIMARY KEY (tenant_id, verification_id),
  UNIQUE (tenant_id, verification_id, possession, sim_swap_state),
  FOREIGN KEY (tenant_id, subscriber_id) REFERENCES subscribers,
  FOREIGN KEY (tenant_id, audience) REFERENCES audiences,
  FOREIGN KEY (tenant_id, purpose, policy_version) REFERENCES policies,
  CHECK (status NOT IN ('manual_review','approved') OR oldest_observed_at IS NOT NULL),
  CHECK (sim_swap_state <> 'detected' OR decision IS NOT DISTINCT FROM 'deny'),
  CHECK (decision IS DISTINCT FROM 'allow' OR possession = 'verified'),
  CHECK (status NOT IN ('verified','approved','manual_review') OR possession = 'verified')
);

CREATE TABLE code_sends (
  tenant_id       text NOT NULL,
  operation_id    uuid NOT NULL DEFAULT gen_random_uuid(),
  verification_id text NOT NULL,
  channel         text NOT NULL CHECK (channel IN ('sms','voice')),
  adapter_id      text NOT NULL,
  code_model      text NOT NULL CHECK (code_model IN ('telcoguard','provider')),
  state           text NOT NULL DEFAULT 'pending'
                    CHECK (state IN ('pending','sending','accepted','rejected','not_sent','ambiguous')),
  code_hmac       bytea,           -- never the code
  code_key_version int,
  code_ciphertext bytea,           -- only while state = 'pending'
  provider_ref    text,
  failed_attempts smallint NOT NULL DEFAULT 0 CHECK (failed_attempts BETWEEN 0 AND 5),
  created_at      timestamptz NOT NULL DEFAULT clock(),
  code_expires_at timestamptz NOT NULL,
  superseded_at   timestamptz,
  consumed_at     timestamptz,
  PRIMARY KEY (tenant_id, operation_id),
  FOREIGN KEY (tenant_id, verification_id) REFERENCES verifications ON DELETE CASCADE,
  CHECK (code_model = 'provider' OR code_hmac IS NOT NULL),
  CHECK (state = 'pending' OR code_ciphertext IS NULL)
);
-- At most one usable code, and at most one send in flight. A send in flight does not yet replace the usable code.
CREATE UNIQUE INDEX code_sends_one_live ON code_sends (tenant_id, verification_id)
  WHERE superseded_at IS NULL AND consumed_at IS NULL AND state IN ('accepted','ambiguous','rejected');
CREATE UNIQUE INDEX code_sends_one_in_flight ON code_sends (tenant_id, verification_id)
  WHERE state IN ('pending','sending');

CREATE TABLE evidence_issues (
  tenant_id       text NOT NULL,
  jti             text NOT NULL,
  verification_id text NOT NULL,
  issued_at       timestamptz NOT NULL,
  expires_at      timestamptz NOT NULL,
  superseded_at   timestamptz,
  consumed_at     timestamptz,
  PRIMARY KEY (tenant_id, jti),
  FOREIGN KEY (tenant_id, verification_id) REFERENCES verifications ON DELETE CASCADE,
  CHECK (expires_at <= issued_at + interval '120 seconds')
);

-- What a request may change directly. Inside the SECURITY DEFINER functions current_user is tg_owner.
CREATE FUNCTION request_role() RETURNS boolean LANGUAGE sql STABLE AS
  $$ SELECT pg_has_role(current_user, 'tg_app', 'MEMBER') AND NOT pg_has_role(current_user, 'tg_owner', 'MEMBER') $$;

CREATE FUNCTION guard_verification() RETURNS trigger LANGUAGE plpgsql SET search_path = tg, pg_temp AS $$
BEGIN
  IF NOT request_role() THEN RETURN NEW; END IF;
  IF TG_OP = 'INSERT' THEN
    IF NEW.status IN ('approved','manual_review') OR NEW.evidence_blocked_at IS NOT NULL
       OR NEW.decision_source IN ('manual_review','review_timeout') THEN
      RAISE EXCEPTION 'review outcomes are written only by the review functions' USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
  END IF;
  IF NEW.status IN ('approved','manual_review') AND NEW.status IS DISTINCT FROM OLD.status
     OR NEW.decision_source IN ('manual_review','review_timeout')
        AND NEW.decision_source IS DISTINCT FROM OLD.decision_source THEN
    RAISE EXCEPTION 'review outcomes are written only by the review functions' USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF OLD.status NOT IN ('checking_network','code_available','code_sent')
     AND (NEW.status, NEW.method, NEW.possession, NEW.sim_swap_state, NEW.signals, NEW.network_check,
          NEW.system_decision, NEW.decision, NEW.decision_source, NEW.decision_reasons, NEW.oldest_observed_at,
          NEW.completed_at)
     IS DISTINCT FROM (OLD.status, OLD.method, OLD.possession, OLD.sim_swap_state, OLD.signals, OLD.network_check,
          OLD.system_decision, OLD.decision, OLD.decision_source, OLD.decision_reasons, OLD.oldest_observed_at,
          OLD.completed_at) THEN
    RAISE EXCEPTION 'a queued or finished verification cannot be rewritten' USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF OLD.evidence_blocked_at IS NOT NULL AND NEW.evidence_blocked_at IS DISTINCT FROM OLD.evidence_blocked_at THEN
    RAISE EXCEPTION 'a block is permanent' USING ERRCODE = 'insufficient_privilege';
  END IF;
  IF OLD.status NOT IN ('checking_network','code_available','code_sent')
     AND NEW.collect_by IS NOT NULL AND NEW.collect_by IS DISTINCT FROM OLD.collect_by THEN
    RAISE EXCEPTION 'collect_by can only be cleared' USING ERRCODE = 'insufficient_privilege';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER verifications_guard BEFORE INSERT OR UPDATE ON verifications
  FOR EACH ROW EXECUTE FUNCTION guard_verification();

CREATE FUNCTION evidence_marks_stay() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.consumed_at IS NOT NULL AND NEW.consumed_at IS DISTINCT FROM OLD.consumed_at
     OR OLD.superseded_at IS NOT NULL AND NEW.superseded_at IS DISTINCT FROM OLD.superseded_at THEN
    RAISE EXCEPTION 'consumed and superseded marks are permanent' USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER evidence_marks BEFORE UPDATE ON evidence_issues FOR EACH ROW EXECUTE FUNCTION evidence_marks_stay();

CREATE TABLE operators (
  tenant_id       text NOT NULL REFERENCES tenants,
  operator_id     text NOT NULL CHECK (operator_id ~ '^opr_[0-9a-f]{32}$'),
  idp_issuer      text NOT NULL,
  idp_subject     text NOT NULL,
  display_name    text NOT NULL,
  role            text NOT NULL CHECK (role IN ('viewer','reviewer')),
  tenant_user_ref text,
  disabled_at     timestamptz,
  PRIMARY KEY (tenant_id, operator_id),
  UNIQUE (idp_issuer, idp_subject)
);

CREATE TABLE operator_sessions (
  token_hmac   bytea PRIMARY KEY,
  tenant_id    text NOT NULL,
  operator_id  text NOT NULL,
  auth_time    timestamptz NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT clock(),
  last_seen_at timestamptz NOT NULL DEFAULT clock(),
  ends_at      timestamptz NOT NULL,
  revoked_at   timestamptz,
  FOREIGN KEY (tenant_id, operator_id) REFERENCES operators
);

CREATE TABLE oidc_states (
  state_hmac    bytea PRIMARY KEY,
  nonce         text NOT NULL,
  pkce_verifier text NOT NULL,
  fresh_login   boolean NOT NULL DEFAULT false,
  created_at    timestamptz NOT NULL DEFAULT clock(),  -- a fresh login needs auth_time after this
  redirect_uri  text NOT NULL,
  expires_at    timestamptz NOT NULL
);

CREATE TABLE review_cases (
  tenant_id       text NOT NULL,
  verification_id text NOT NULL,
  -- copied facts, kept true by the foreign key below
  possession      text NOT NULL CHECK (possession = 'verified'),
  sim_swap_state  text NOT NULL CHECK (sim_swap_state <> 'detected'),
  state           text NOT NULL DEFAULT 'pending'
                    CHECK (state IN ('pending','approved','rejected','expired','closed')),
  version         int NOT NULL DEFAULT 1,
  required_approvals smallint NOT NULL DEFAULT 1 CHECK (required_approvals BETWEEN 1 AND 2),
  requested_at    timestamptz NOT NULL DEFAULT clock(),
  expires_at      timestamptz NOT NULL,
  decided_at      timestamptz,
  decided_by      text,
  PRIMARY KEY (tenant_id, verification_id),
  FOREIGN KEY (tenant_id, verification_id, possession, sim_swap_state)
    REFERENCES verifications (tenant_id, verification_id, possession, sim_swap_state),
  FOREIGN KEY (tenant_id, decided_by) REFERENCES operators (tenant_id, operator_id),
  CHECK (expires_at <= requested_at + interval '20 minutes'),
  CHECK ((state IN ('approved','rejected')) = (decided_by IS NOT NULL))
);

CREATE FUNCTION review_final() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.state <> 'pending' THEN
    RAISE EXCEPTION 'review case is final' USING ERRCODE = 'check_violation';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER review_cases_final BEFORE UPDATE ON review_cases FOR EACH ROW EXECUTE FUNCTION review_final();

CREATE TABLE review_reasons (   -- operator free text, separate so it can be redacted
  tenant_id       text NOT NULL,
  reason_id       uuid NOT NULL DEFAULT gen_random_uuid(),
  verification_id text NOT NULL,
  reason          text CHECK (length(reason) BETWEEN 5 AND 200),
  actor_name      text NOT NULL DEFAULT '',  -- the operator's display name as it was then
  redacted_at     timestamptz,
  created_at      timestamptz NOT NULL DEFAULT clock(),
  PRIMARY KEY (tenant_id, reason_id)
);

CREATE TABLE audit_events (
  event_id    bigint GENERATED ALWAYS AS IDENTITY,
  occurred_at timestamptz NOT NULL DEFAULT clock(),
  tenant_id   text NOT NULL,
  actor_type  text NOT NULL CHECK (actor_type IN ('system','api_key','operator','admin')),
  actor_id    text NOT NULL,
  action      text NOT NULL,
  target_id   text NOT NULL,
  case_version int,
  detail      jsonb NOT NULL DEFAULT '{}',  -- ids, states, reason_id, reason HMAC; never free text or numbers
  PRIMARY KEY (occurred_at, event_id)
) PARTITION BY RANGE (occurred_at);
CREATE TABLE audit_events_2026_12 PARTITION OF audit_events FOR VALUES FROM ('2026-12-01 00:00+00') TO ('2027-01-01 00:00+00');
CREATE TABLE audit_events_2027_01 PARTITION OF audit_events FOR VALUES FROM ('2027-01-01 00:00+00') TO ('2027-02-01 00:00+00');
CREATE TABLE audit_events_default PARTITION OF audit_events DEFAULT;

CREATE FUNCTION audit_is_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'audit_events is append-only' USING ERRCODE = 'insufficient_privilege';
END $$;
CREATE TRIGGER audit_no_change BEFORE UPDATE OR DELETE ON audit_events
  FOR EACH ROW EXECUTE FUNCTION audit_is_append_only();

-- The newest entry each tenant's trail had in the archive, written by the export only (the roles that serve requests
-- and sweep cannot). An archive that no longer holds it has been cut.
CREATE TABLE audit_marks (
  tenant_id text PRIMARY KEY,
  seq       bigint NOT NULL,
  mac       bytea NOT NULL,
  at        timestamptz NOT NULL DEFAULT clock()
);

CREATE TABLE outbox (
  outbox_id     bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  tenant_id     text NOT NULL,
  kind          text NOT NULL CHECK (kind IN ('send_code','audit_export','review_event')),
  ref_id        text NOT NULL,     -- ids only; no number, no code
  available_at  timestamptz NOT NULL DEFAULT clock(),
  claimed_until timestamptz,
  attempts      int NOT NULL DEFAULT 0,
  done_at       timestamptz,
  created_at    timestamptz NOT NULL DEFAULT clock(),
  UNIQUE (tenant_id, kind, ref_id)
);

CREATE TABLE idempotency (
  tenant_id   text NOT NULL,
  operation   text NOT NULL,
  idem_key    text NOT NULL,
  fingerprint bytea NOT NULL,      -- keyed HMAC of the request
  state       text NOT NULL DEFAULT 'in_progress' CHECK (state IN ('in_progress','done')),
  http_status smallint,
  body_ciphertext bytea,           -- may hold an evidence token
  owner       text NOT NULL,     -- the attempt that may act under this key; another takes over after the lease
  locked_until timestamptz NOT NULL DEFAULT clock() + interval '30 seconds',
  ref         text,              -- what the key's effect made, written in the same transaction as the effect
  created_at  timestamptz NOT NULL DEFAULT clock(),
  expires_at  timestamptz NOT NULL DEFAULT clock() + interval '24 hours',
  PRIMARY KEY (tenant_id, operation, idem_key)
);

-- Rate-limit state
CREATE TABLE limit_events (      -- exact sliding windows for number, source and address limits
  tenant_id  text NOT NULL,
  scope      text NOT NULL,      -- which limit
  limit_key  bytea NOT NULL,     -- subscriber id bytes, or HMAC of what is counted
  at         timestamptz NOT NULL DEFAULT clock(),
  ref        uuid                -- the send it counts; removed if that send certainly did not happen
);
CREATE TABLE cooldowns (
  tenant_id text NOT NULL,
  scope     text NOT NULL,
  limit_key bytea NOT NULL,
  blocked_until timestamptz NOT NULL,
  level     smallint NOT NULL DEFAULT 1,
  PRIMARY KEY (tenant_id, scope, limit_key)
);
CREATE TABLE rate_buckets (      -- request rates: one row per caller address or tenant (GCRA)
  tenant_id  text NOT NULL,      -- '-' for a caller address
  scope      text NOT NULL,
  limit_key  bytea NOT NULL,
  tat        timestamptz NOT NULL,  -- when the bucket will be empty again
  PRIMARY KEY (tenant_id, scope, limit_key)
);
CREATE TABLE code_stats (        -- submitted and wrong codes per tenant and second, for the attack threshold
  tenant_id text NOT NULL,
  at        timestamptz NOT NULL,
  shard     smallint NOT NULL,
  submitted int NOT NULL,
  wrong     int NOT NULL,
  PRIMARY KEY (tenant_id, at, shard)
);
CREATE TABLE attack_modes (      -- elevated mode holds while until is in the future
  tenant_id text PRIMARY KEY,
  until     timestamptz NOT NULL
);
CREATE TABLE alarms (
  tenant_id  text NOT NULL,      -- '*' for the deployment
  kind       text NOT NULL,
  opened_at  timestamptz NOT NULL DEFAULT clock(),
  last_at    timestamptz NOT NULL DEFAULT clock(),  -- when it was last so
  cleared_at timestamptz,
  logged_at  timestamptz
);
CREATE UNIQUE INDEX alarms_one_open ON alarms (tenant_id, kind) WHERE cleared_at IS NULL;
CREATE TABLE prices (
  adapter_id text NOT NULL, channel text NOT NULL, country text NOT NULL,
  max_cost_minor int NOT NULL CHECK (max_cost_minor > 0),
  PRIMARY KEY (adapter_id, channel, country)
);
CREATE TABLE budgets (           -- one row per tenant plus '*' for global; lock to reserve
  budget_id text PRIMARY KEY, daily_cap_minor bigint NOT NULL, kill_switch boolean NOT NULL DEFAULT false,
  -- the most of each of the tenant's caps one destination country may use
  country_share_percent int NOT NULL DEFAULT 50 CHECK (country_share_percent BETWEEN 0 AND 100)
);
CREATE TABLE spend (
  tenant_id    text NOT NULL,
  operation_id uuid NOT NULL,
  country      text NOT NULL,
  amount_minor int NOT NULL,
  state        text NOT NULL DEFAULT 'reserved' CHECK (state IN ('reserved','spent','released')),
  at           timestamptz NOT NULL DEFAULT clock(),
  PRIMARY KEY (tenant_id, operation_id)
);
CREATE TABLE callback_events (
  adapter_id text NOT NULL, event_id text NOT NULL, received_at timestamptz NOT NULL DEFAULT clock(),
  PRIMARY KEY (adapter_id, event_id)
);
CREATE TABLE mock.demo_messages (
  tenant_id text NOT NULL, verification_id text NOT NULL, channel text NOT NULL, code text NOT NULL,
  sent_at timestamptz NOT NULL DEFAULT clock(), expires_at timestamptz NOT NULL DEFAULT clock() + interval '10 minutes'
);

-- demo_scenario of a verification: read by the simulation only, never present in production
CREATE TABLE mock.scenarios (
  tenant_id text NOT NULL, verification_id text NOT NULL, scenario text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT clock(),
  PRIMARY KEY (tenant_id, verification_id)
);

-- Indexes; each serves a named query in this document
CREATE INDEX q_latest_verification ON verifications (tenant_id, created_at DESC, verification_id);
CREATE INDEX q_by_subscriber       ON verifications (tenant_id, subscriber_id, verification_id);
CREATE INDEX q_live_by_subscriber  ON verifications (tenant_id, subscriber_id, purpose, audience)
  WHERE status IN ('checking_network','code_available','code_sent','manual_review');
CREATE INDEX q_expire_flows        ON verifications (expires_at)
  WHERE status IN ('checking_network','code_available','code_sent');
CREATE INDEX q_purge_numbers       ON verifications (expires_at) WHERE phone_ciphertext IS NOT NULL;
CREATE INDEX q_review_queue        ON review_cases (tenant_id, requested_at) WHERE state = 'pending';
CREATE INDEX q_review_expiry       ON review_cases (expires_at) WHERE state = 'pending';
CREATE INDEX q_evidence_by_vrf     ON evidence_issues (tenant_id, verification_id, issued_at DESC);
CREATE INDEX q_history             ON audit_events (tenant_id, target_id, occurred_at DESC);
CREATE INDEX q_outbox_claim        ON outbox (available_at, outbox_id) WHERE done_at IS NULL;
CREATE INDEX q_stuck_sends         ON code_sends (created_at) WHERE state IN ('pending','sending','ambiguous');
CREATE INDEX q_limit_window        ON limit_events (tenant_id, scope, limit_key, at);
CREATE INDEX q_limit_ref           ON limit_events (tenant_id, ref) WHERE ref IS NOT NULL;
CREATE INDEX q_limit_purge         ON limit_events (at);
CREATE INDEX q_verification_purge  ON verifications (created_at);
CREATE INDEX q_spend_window        ON spend (tenant_id, at) WHERE state <> 'released';
CREATE INDEX q_idem_purge          ON idempotency (expires_at);
CREATE INDEX q_subscriber_purge    ON subscribers (last_seen_at);
CREATE INDEX q_swap_purge          ON subscribers (sim_swap_until) WHERE sim_swap_until IS NOT NULL;
CREATE INDEX q_cleared_purge       ON subscribers (sim_swap_cleared_at) WHERE sim_swap_cleared_at IS NOT NULL;
CREATE INDEX q_demo_inbox          ON mock.demo_messages (tenant_id, verification_id, sent_at DESC);
CREATE INDEX q_demo_purge          ON mock.demo_messages (expires_at);

-- Tenant isolation
DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['tenants','audiences','policies','subscribers','subscriber_lookups',
    'pairwise_subjects','verifications','code_sends','evidence_issues','operators','review_cases','review_reasons',
    'audit_events','outbox','idempotency','limit_events','cooldowns','rate_buckets','code_stats','attack_modes',
    'alarms','spend'] LOOP
    EXECUTE format('ALTER TABLE tg.%I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('CREATE POLICY tenant_only ON tg.%I TO tg_app USING (tenant_id = tg.current_tenant()) '
                   'WITH CHECK (tenant_id = tg.current_tenant())', t);
  END LOOP;
END $$;

ALTER TABLE budgets ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_and_global ON budgets FOR SELECT TO tg_app USING (budget_id IN ('*', tg.current_tenant()));
-- a finished idempotency record can be neither changed nor removed by a request
CREATE POLICY open_claims_update ON idempotency AS RESTRICTIVE FOR UPDATE TO tg_app
  USING (state = 'in_progress') WITH CHECK (true);
CREATE POLICY open_claims_delete ON idempotency AS RESTRICTIVE FOR DELETE TO tg_app USING (state = 'in_progress');
ALTER TABLE mock.scenarios ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_only ON mock.scenarios TO tg_app
  USING (tenant_id = tg.current_tenant()) WITH CHECK (tenant_id = tg.current_tenant());
ALTER TABLE mock.demo_messages ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_only ON mock.demo_messages TO tg_app
  USING (tenant_id = tg.current_tenant()) WITH CHECK (tenant_id = tg.current_tenant());

GRANT USAGE ON SCHEMA mock TO tg_app, tg_worker;   -- mock deployments only
GRANT SELECT, INSERT ON mock.demo_messages, mock.scenarios TO tg_app;
GRANT SELECT, DELETE ON mock.scenarios TO tg_worker;
GRANT SELECT, DELETE ON mock.demo_messages TO tg_worker;
GRANT USAGE ON SCHEMA tg TO tg_app, tg_worker, tg_archiver, tg_admin;
-- tg_app: every write it may make directly. Section 3.1 says why.
GRANT SELECT ON tenants, audiences, policies, prices, operators, budgets, review_cases, review_reasons,
  cooldowns, attack_modes, audit_events TO tg_app;
GRANT SELECT ON subscribers, subscriber_lookups, pairwise_subjects, verifications, code_sends, evidence_issues,
  outbox, idempotency, limit_events TO tg_app;
GRANT INSERT (tenant_id, subscriber_id) ON subscribers TO tg_app;
GRANT UPDATE (last_seen_at, has_verification) ON subscribers TO tg_app;
GRANT INSERT ON subscriber_lookups, pairwise_subjects, verifications, evidence_issues, callback_events TO tg_app;
GRANT UPDATE (status, method, possession, sim_swap_state, signals, network_check, system_decision, decision,
  decision_source, decision_reasons, oldest_observed_at, phone_ciphertext, phone_key_version, send_count,
  completed_at, collect_by, evidence_blocked_at) ON verifications TO tg_app;
GRANT INSERT (tenant_id, operation_id, verification_id, channel, adapter_id, code_model, code_hmac,
  code_key_version, code_ciphertext, code_expires_at) ON code_sends TO tg_app;
GRANT UPDATE (superseded_at) ON code_sends TO tg_app;
GRANT UPDATE (superseded_at, consumed_at) ON evidence_issues TO tg_app;
GRANT INSERT (tenant_id, kind, ref_id, available_at) ON outbox TO tg_app;
GRANT INSERT (tenant_id, operation, idem_key, fingerprint, owner) ON idempotency TO tg_app;
GRANT UPDATE (state, http_status, body_ciphertext, owner, locked_until, ref) ON idempotency TO tg_app;
GRANT DELETE ON idempotency TO tg_app;
GRANT INSERT (tenant_id, scope, limit_key, ref) ON limit_events TO tg_app;
GRANT INSERT (tenant_id, actor_type, actor_id, action, target_id, case_version, detail) ON audit_events TO tg_app;
-- administrator CLI
GRANT SELECT, INSERT, UPDATE ON tenants, api_keys, audiences, policies, operators, prices, budgets TO tg_admin;
GRANT SELECT, UPDATE (revoked_at) ON operator_sessions TO tg_admin;
GRANT INSERT ON audit_events TO tg_admin;
GRANT SELECT, INSERT ON audit_events TO tg_worker;
GRANT SELECT, DELETE ON oidc_states TO tg_worker;
GRANT INSERT ON alarms TO tg_worker;
GRANT SELECT (tenant_id, max_pending_reviews) ON tenants TO tg_worker;  -- to close queue alarms
GRANT SELECT ON audit_events TO tg_archiver;
GRANT SELECT, INSERT, UPDATE ON audit_marks TO tg_archiver;
GRANT SELECT (tenant_id) ON tenants TO tg_archiver;
GRANT SELECT, DELETE ON audit_marks TO tg_admin;       -- a person clears a record after looking
GRANT SELECT, UPDATE, DELETE ON verifications, code_sends, evidence_issues, review_cases, review_reasons, outbox,
  idempotency, limit_events, cooldowns, rate_buckets, code_stats, attack_modes, alarms, spend, callback_events,
  subscribers, subscriber_lookups, pairwise_subjects, operator_sessions, oidc_states TO tg_worker;
GRANT SELECT ON budgets TO tg_worker;  -- the kill switch is looked at again before dispatch
GRANT INSERT ON outbox TO tg_worker;

-- Every budget or kill-switch change is audited, whoever makes it.
CREATE FUNCTION audit_budget() RETURNS trigger LANGUAGE plpgsql SET search_path = tg, pg_temp AS $$
BEGIN
  INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id, detail)
    VALUES (NEW.budget_id, 'admin', session_user, 'budget.set', NEW.budget_id,
            jsonb_build_object('daily_cap_minor', NEW.daily_cap_minor, 'kill_switch', NEW.kill_switch));
  RETURN NEW;
END $$;
CREATE TRIGGER budgets_audit AFTER INSERT OR UPDATE ON budgets FOR EACH ROW EXECUTE FUNCTION audit_budget();

-- Authentication happens before the tenant is known, through narrow functions only.
CREATE FUNCTION auth_api_key(p_key_id text)
RETURNS TABLE (tenant_id text, secret_hmac bytea, scopes text[], audiences text[])
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = tg, pg_temp AS $$
  SELECT k.tenant_id, k.secret_hmac, k.scopes, k.audiences FROM api_keys k
  JOIN tenants t USING (tenant_id)
  WHERE k.key_id = p_key_id AND k.revoked_at IS NULL AND t.disabled_at IS NULL $$;
REVOKE ALL ON FUNCTION auth_api_key(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION auth_api_key(text), current_tenant() TO tg_app;

-- Request rates. Every bucket given is taken from only if all of them have room; otherwise nothing changes and the
-- refused ones are returned with their waits. The 'ip' bucket is shared by all tenants. GCRA: with one request
-- every p_interval_us on average, p_burst may arrive at once.
CREATE FUNCTION take_rate(p_scopes text[], p_keys bytea[], p_interval_us bigint[], p_burst int[])
RETURNS TABLE (scope text, wait interval) LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
#variable_conflict use_column
DECLARE
  owner text;
  t timestamptz;
  tats timestamptz[] := '{}';
  held timestamptz;
  step interval;
  refused boolean := false;
BEGIN
  FOR i IN 1 .. cardinality(p_scopes) LOOP   -- callers pass 'ip' before 'tenant': one lock order
    owner := CASE WHEN p_scopes[i] = 'ip' THEN '-' ELSE current_tenant() END;
    INSERT INTO rate_buckets (tenant_id, scope, limit_key, tat) VALUES (owner, p_scopes[i], p_keys[i], clock())
      ON CONFLICT DO NOTHING;
    SELECT r.tat INTO held FROM rate_buckets r WHERE r.tenant_id = owner AND r.scope = p_scopes[i]
      AND r.limit_key = p_keys[i] FOR UPDATE;
    tats := tats || held;
  END LOOP;
  t := clock();
  FOR i IN 1 .. cardinality(p_scopes) LOOP
    step := p_interval_us[i] * interval '1 microsecond';
    -- a bucket is never more than p_burst steps ahead; one that is means the clock went back, and it starts over
    IF tats[i] - t > p_burst[i] * step THEN tats[i] := t; END IF;
    IF greatest(tats[i], t) - t > (p_burst[i] - 1) * step THEN
      refused := true;
      scope := p_scopes[i];
      wait := greatest(tats[i], t) - t - (p_burst[i] - 1) * step;
      RETURN NEXT;
    END IF;
  END LOOP;
  IF refused THEN RETURN; END IF;
  FOR i IN 1 .. cardinality(p_scopes) LOOP
    owner := CASE WHEN p_scopes[i] = 'ip' THEN '-' ELSE current_tenant() END;
    UPDATE rate_buckets r SET tat = greatest(tats[i], t) + p_interval_us[i] * interval '1 microsecond'
      WHERE r.tenant_id = owner AND r.scope = p_scopes[i] AND r.limit_key = p_keys[i];
  END LOOP;
END $$;

-- Is the tenant under attack? Crossed when, in the last hour, wrong codes are at least 100 and at least 15% of
-- submitted codes, or at least 1000. The mode lasts until an hour after the threshold was last crossed. It never
-- refuses anyone by itself: it only tightens the per-number rule in submit_code.
CREATE FUNCTION under_attack() RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  v_tenant text := current_tenant();
  t timestamptz := clock();
  sent bigint;
  bad bigint;
  last_from timestamptz;
BEGIN
  SELECT coalesce(sum(submitted), 0), coalesce(sum(wrong), 0) INTO sent, bad FROM code_stats
    WHERE tenant_id = v_tenant AND at > t - interval '1 hour';
  IF bad >= 1000 OR (bad >= 100 AND bad * 100 >= sent * 15) THEN
    -- the window stays crossed until the newest bucket that still carries it over leaves
    SELECT max(x.at) INTO last_from FROM (
      SELECT at, sum(sum(submitted)) OVER w AS s, sum(sum(wrong)) OVER w AS r FROM code_stats
       WHERE tenant_id = v_tenant AND at > t - interval '1 hour' GROUP BY at WINDOW w AS (ORDER BY at DESC)) x
     WHERE x.r >= 1000 OR (x.r >= 100 AND x.r * 100 >= x.s * 15);
    INSERT INTO attack_modes (tenant_id, until) VALUES (v_tenant, last_from + interval '2 hours')
      ON CONFLICT (tenant_id) DO UPDATE SET until = excluded.until;
    INSERT INTO alarms (tenant_id, kind) VALUES (v_tenant, 'elevated_mode')
      ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO NOTHING;
    RETURN true;
  END IF;
  UPDATE attack_modes SET until = t + interval '1 hour' WHERE tenant_id = v_tenant AND until > t + interval '1 hour';
  RETURN EXISTS (SELECT 1 FROM attack_modes WHERE tenant_id = v_tenant AND until > t);
END $$;
REVOKE ALL ON FUNCTION under_attack() FROM PUBLIC;

-- Atomic code check. The subscriber row lock serialises every verification and replica for one number; an
-- advisory lock per source key does the same across numbers. p_initiator is NULL for a service initiator.
CREATE FUNCTION submit_code(p_verification_id text, p_code_hmac bytea, p_initiator bytea, p_session bytea,
                            p_address bytea, p_max int DEFAULT 5)
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  v_tenant text := current_tenant();
  max_wrong int := least(greatest(coalesce(p_max, 5), 1), 5);  -- a caller can only tighten the rule
  v verifications%ROWTYPE;
  s code_sends%ROWTYPE;
  k bytea;
  correct boolean;
  elevated boolean;
  r record;
  wrong_count int;
  lvl smallint;
  hold interval;
  until_at timestamptz;
BEGIN
  SELECT * INTO v FROM verifications WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
  IF NOT FOUND THEN RETURN 'not_found'; END IF;
  k := uuid_send(v.subscriber_id);
  PERFORM 1 FROM subscribers WHERE tenant_id = v_tenant AND subscriber_id = v.subscriber_id FOR NO KEY UPDATE;
  PERFORM pg_advisory_xact_lock(hashtextextended(x.name, 0)) FROM (
    SELECT 'wrong:' || v_tenant || ':' || u.scope || ':' || encode(u.key, 'hex') AS name
      FROM (VALUES ('wrong_init', p_initiator), ('wrong_sess', p_session), ('wrong_ip', p_address)) u(scope, key)
     WHERE u.key IS NOT NULL ORDER BY 1) x;

  IF EXISTS (SELECT 1 FROM cooldowns c WHERE c.tenant_id = v_tenant AND c.blocked_until > clock()
             AND (c.scope, c.limit_key) IN (('number_wrong', k), ('wrong_init', p_initiator),
                                            ('wrong_sess', p_session), ('wrong_ip', p_address))) THEN
    RETURN 'rate_limited';
  END IF;
  SELECT * INTO v FROM verifications WHERE tenant_id = v_tenant AND verification_id = p_verification_id FOR UPDATE;
  IF v.expires_at <= clock() THEN RETURN 'verification_expired'; END IF;
  IF v.status <> 'code_sent' THEN RETURN 'invalid_state'; END IF;

  -- A send the provider rejected for this number looks like any other to the caller.
  SELECT * INTO s FROM code_sends WHERE tenant_id = v_tenant AND verification_id = p_verification_id
    AND superseded_at IS NULL AND consumed_at IS NULL AND state IN ('accepted','ambiguous','rejected') FOR UPDATE;
  IF NOT FOUND OR s.code_expires_at <= clock() THEN RETURN 'code_expired'; END IF;
  IF s.failed_attempts >= 5 THEN RETURN 'attempts_exhausted'; END IF;

  correct := s.code_hmac = p_code_hmac AND s.state <> 'rejected';  -- HMACs: timing does not reveal the code
  INSERT INTO code_stats (tenant_id, at, shard, submitted, wrong)
    VALUES (v_tenant, date_trunc('second', clock()), floor(random() * 8), 1, CASE WHEN correct THEN 0 ELSE 1 END)
    ON CONFLICT (tenant_id, at, shard) DO UPDATE
    SET submitted = code_stats.submitted + 1, wrong = code_stats.wrong + excluded.wrong;
  IF correct THEN
    PERFORM under_attack();
    UPDATE code_sends SET consumed_at = clock()
      WHERE tenant_id = v_tenant AND operation_id = s.operation_id;
    RETURN 'correct';                 -- caller applies policy in this same transaction
  END IF;

  elevated := under_attack();
  UPDATE code_sends SET failed_attempts = least(failed_attempts + 1, 5)
    WHERE tenant_id = v_tenant AND operation_id = s.operation_id;
  FOR r IN SELECT * FROM (VALUES
      ('number_wrong', k, CASE WHEN elevated THEN least(max_wrong, 2) ELSE max_wrong END),
      ('wrong_init', p_initiator, 5), ('wrong_sess', p_session, 5), ('wrong_ip', p_address, 20)) u(scope, key, most)
    WHERE u.key IS NOT NULL LOOP
    INSERT INTO limit_events (tenant_id, scope, limit_key) VALUES (v_tenant, r.scope, r.key);
    SELECT count(*) INTO wrong_count FROM limit_events WHERE tenant_id = v_tenant AND scope = r.scope
      AND limit_key = r.key AND at > clock() - interval '15 minutes';
    CONTINUE WHEN wrong_count < r.most;
    -- a repeat within 24 h of the last cooldown's end is longer
    lvl := coalesce((SELECT level FROM cooldowns WHERE tenant_id = v_tenant AND scope = r.scope
      AND limit_key = r.key AND blocked_until > clock() - interval '24 hours'), 0) + 1;
    lvl := least(lvl, CASE WHEN r.scope IN ('wrong_init', 'wrong_sess') THEN 3 ELSE 2 END);
    hold := CASE
      WHEN r.scope IN ('wrong_init', 'wrong_sess') THEN
        (ARRAY[interval '1 hour', interval '6 hours', interval '24 hours'])[lvl]
      WHEN r.scope = 'number_wrong' AND elevated THEN interval '1 hour'
      ELSE (ARRAY[interval '15 minutes', interval '1 hour'])[lvl] END;
    INSERT INTO cooldowns (tenant_id, scope, limit_key, blocked_until, level)
      VALUES (v_tenant, r.scope, r.key, clock() + hold, lvl)
      ON CONFLICT (tenant_id, scope, limit_key)
      DO UPDATE SET blocked_until = excluded.blocked_until, level = excluded.level;
    until_at := greatest(until_at, clock() + hold);
  END LOOP;
  IF until_at IS NULL THEN RETURN 'code_incorrect'; END IF;
  -- only the verification whose own wrong guess used up a limit fails
  UPDATE verifications SET status = 'failed', possession = 'not_verified', completed_at = clock(),
    restart_available_at = until_at, phone_ciphertext = NULL WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
  RETURN 'attempts_exhausted';
END $$;

REVOKE ALL ON FUNCTION take_rate(text[], bytea[], bigint[], int[]),
  submit_code(text, bytea, bytea, bytea, bytea, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION take_rate(text[], bytea[], bigint[], int[]),
  submit_code(text, bytea, bytea, bytea, bytea, int) TO tg_app;

-- Does a remembered detection decide this verification? Its own clean answer outranks the memory only if it
-- covers the tenant's window and was observed after the detection; equal times go to the detection.
CREATE FUNCTION remembered_swap_applies(p_verification_id text, p_at timestamptz DEFAULT clock())
RETURNS boolean LANGUAGE sql VOLATILE SET search_path = tg, pg_temp AS $$
  SELECT coalesce((
    SELECT m.sim_swap_until >= p_at AND NOT coalesce(
             v.sim_swap_state = 'not_detected'
             AND (v.signals #>> '{sim_swap,window_hours}')::int >= t.sim_swap_window_hours
             AND (v.signals #>> '{sim_swap,observed_at}')::timestamptz > m.sim_swap_observed_at, false)
      FROM verifications v
      JOIN subscribers m USING (tenant_id, subscriber_id)
      JOIN tenants t USING (tenant_id)
     WHERE v.tenant_id = current_tenant() AND v.verification_id = p_verification_id), false)
$$;
REVOKE ALL ON FUNCTION remembered_swap_applies(text, timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION remembered_swap_applies(text, timestamptz) TO tg_app;

-- What an approval must acknowledge: every signal without a clean or a detected answer (contract, Gap).
CREATE FUNCTION review_gaps(p_signals jsonb) RETURNS text[] LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE WHEN p_signals IS NULL OR p_signals = '{}' THEN ARRAY['no_risk_checks']
    ELSE ARRAY(SELECT n FROM unnest(ARRAY['sim_swap','network_number_mismatch']) n
                WHERE p_signals #>> ARRAY[n, 'state'] IN ('not_checked','unavailable')) END $$;
GRANT EXECUTE ON FUNCTION review_gaps(jsonb) TO tg_app;

-- One winner per review case; rechecks role, possession and SIM state in the same transaction. The operator's row
-- is locked first, so that disabling or lowering them waits for this decision or is seen by it.
CREATE FUNCTION decide_review(p_verification_id text, p_operator text, p_approve boolean, p_version int,
                              p_reason text, p_reason_mac text DEFAULT '', p_gaps text[] DEFAULT '{}')
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  v_tenant text := current_tenant();
  c review_cases%ROWTYPE;
  v verifications%ROWTYPE;
  o operators%ROWTYPE;
  gaps text[];
  rid uuid;
  queued boolean;
BEGIN
  SELECT * INTO o FROM operators WHERE tenant_id = v_tenant AND operator_id = p_operator AND disabled_at IS NULL
    FOR SHARE;
  IF NOT FOUND OR o.role <> 'reviewer' THEN RETURN 'forbidden'; END IF;
  SELECT * INTO v FROM verifications WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
  IF NOT FOUND THEN RETURN 'not_found'; END IF;
  -- lock order everywhere: subscriber, verification, case
  PERFORM 1 FROM subscribers
    WHERE tenant_id = v_tenant AND subscriber_id = v.subscriber_id FOR NO KEY UPDATE;
  SELECT * INTO v FROM verifications WHERE tenant_id = v_tenant AND verification_id = p_verification_id FOR UPDATE;
  SELECT * INTO c FROM review_cases WHERE tenant_id = v_tenant AND verification_id = p_verification_id FOR UPDATE;
  queued := FOUND;
  IF o.tenant_user_ref IN (v.initiator_ref, v.end_user_ref) THEN RETURN 'self_review_forbidden'; END IF;
  -- a verification that was never queued has nothing to decide
  IF NOT queued THEN
    RETURN CASE WHEN p_approve AND v.possession <> 'verified' THEN 'possession_not_proven' ELSE 'review_not_pending' END;
  END IF;
  IF c.state IN ('approved','rejected') THEN RETURN 'review_already_decided'; END IF;
  IF c.state <> 'pending' OR c.expires_at <= clock() THEN RETURN 'review_not_pending'; END IF;
  IF c.version <> p_version THEN RETURN 'review_version_conflict'; END IF;
  IF p_approve AND (c.possession <> 'verified' OR v.possession <> 'verified') THEN
    RETURN 'possession_not_proven';
  END IF;
  IF p_approve AND (c.sim_swap_state = 'detected' OR remembered_swap_applies(p_verification_id)) THEN
    RETURN 'review_not_pending';
  END IF;
  -- least() ignores NULL, which would leave only the transaction expiry, up to 24 h away: refuse instead.
  IF p_approve AND v.oldest_observed_at IS NULL THEN RETURN 'observation_missing'; END IF;
  gaps := review_gaps(v.signals);
  IF p_approve AND NOT (coalesce(p_gaps, '{}') @> gaps AND coalesce(p_gaps, '{}') <@ gaps) THEN
    RETURN 'acknowledgement_required';
  END IF;

  UPDATE review_cases SET state = CASE WHEN p_approve THEN 'approved' ELSE 'rejected' END, version = version + 1,
    decided_at = clock(), decided_by = p_operator
    WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
  UPDATE verifications SET status = CASE WHEN p_approve THEN 'approved' ELSE 'denied' END,
    decision = CASE WHEN p_approve THEN 'allow' ELSE 'deny' END, decision_source = 'manual_review',
    decision_reasons = decision_reasons || CASE WHEN p_approve THEN 'review_approved' ELSE 'review_rejected' END,
    completed_at = clock(),
    collect_by = CASE WHEN p_approve THEN least(txn_expires_at, oldest_observed_at + interval '30 minutes') END
    WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
  INSERT INTO review_reasons (tenant_id, verification_id, reason, actor_name)
    VALUES (v_tenant, p_verification_id, p_reason, o.display_name) RETURNING reason_id INTO rid;
  INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id, case_version, detail)
    VALUES (v_tenant, 'operator', p_operator, CASE WHEN p_approve THEN 'review.approved' ELSE 'review.rejected' END,
            p_verification_id, c.version + 1, jsonb_build_object('reason_id', rid, 'reason_mac', p_reason_mac,
              'from', c.state, 'to', CASE WHEN p_approve THEN 'approved' ELSE 'rejected' END,
              'policy_version', v.policy_version, 'sim_swap', v.sim_swap_state,
              'network_number_mismatch', v.signals #>> '{network_number_mismatch,state}', 'txn_id', v.txn_id,
              'acknowledged_gaps', to_jsonb(CASE WHEN p_approve THEN gaps ELSE '{}' END)));
  INSERT INTO outbox (tenant_id, kind, ref_id)
    VALUES (v_tenant, 'review_event', p_verification_id || ':' || (c.version + 1));
  -- a warning, not a refusal: one reviewer approving more than 20 cases in an hour (starting value, untested)
  IF p_approve AND (SELECT count(*) FROM audit_events WHERE tenant_id = v_tenant AND action = 'review.approved'
                     AND actor_id = p_operator AND occurred_at > clock() - interval '1 hour') > 20 THEN
    INSERT INTO alarms (tenant_id, kind) VALUES (v_tenant, 'review_rate:' || p_operator)
      ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO UPDATE SET last_at = clock();
  END IF;
  RETURN 'ok';
END $$;
REVOKE ALL ON FUNCTION decide_review(text, text, boolean, int, text, text, text[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION decide_review(text, text, boolean, int, text, text, text[]) TO tg_app;

-- Stop evidence for an approved case. Only the first call writes anything. The verification row lock orders it
-- against consumption (§5.5), so already_consumed is read after whichever came first.
CREATE FUNCTION block_evidence(p_verification_id text, p_operator text, p_reason text, p_reason_mac text)
RETURNS TABLE (result text, blocked_at timestamptz, already_consumed boolean)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  v_tenant text := current_tenant();
  v verifications%ROWTYPE;
  o operators%ROWTYPE;
  rid uuid;
BEGIN
  SELECT * INTO o FROM operators WHERE tenant_id = v_tenant AND operator_id = p_operator AND disabled_at IS NULL
    FOR SHARE;
  IF NOT FOUND OR o.role <> 'reviewer' THEN result := 'forbidden'; RETURN NEXT; RETURN; END IF;
  SELECT * INTO v FROM verifications WHERE tenant_id = v_tenant AND verification_id = p_verification_id FOR UPDATE;
  IF NOT FOUND THEN result := 'not_found'; RETURN NEXT; RETURN; END IF;
  IF v.status <> 'approved' THEN result := 'invalid_state'; RETURN NEXT; RETURN; END IF;
  blocked_at := v.evidence_blocked_at;
  IF blocked_at IS NULL THEN
    blocked_at := clock();
    UPDATE verifications SET evidence_blocked_at = blocked_at, collect_by = NULL
      WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
    INSERT INTO review_reasons (tenant_id, verification_id, reason, actor_name)
      VALUES (v_tenant, p_verification_id, p_reason, o.display_name) RETURNING reason_id INTO rid;
    INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id, case_version, detail)
      SELECT v_tenant, 'operator', p_operator, 'evidence.blocked', p_verification_id, c.version,
             jsonb_build_object('reason_id', rid, 'reason_mac', p_reason_mac, 'policy_version', v.policy_version)
        FROM review_cases c WHERE c.tenant_id = v_tenant AND c.verification_id = p_verification_id;
    INSERT INTO outbox (tenant_id, kind, ref_id)
      VALUES (v_tenant, 'review_event', p_verification_id || ':blocked');
  END IF;
  result := 'ok';
  already_consumed := EXISTS (SELECT 1 FROM evidence_issues e WHERE e.tenant_id = v_tenant
                       AND e.verification_id = p_verification_id AND e.consumed_at IS NOT NULL);
  RETURN NEXT;
END $$;
REVOKE ALL ON FUNCTION block_evidence(text, text, text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION block_evidence(text, text, text, text) TO tg_app;

-- Queue a case, or end the verification without one. Called in the transaction that completes policy.
CREATE FUNCTION queue_review(p_verification_id text, p_max_wait interval DEFAULT interval '20 minutes',
                             p_full boolean DEFAULT false)  -- the simulation's full queue
RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  v_tenant text := current_tenant();
  v verifications%ROWTYPE;
  cap int;
  waiting int; by_initiator int; by_session int; by_address int;
  until_at timestamptz;
  t timestamptz := clock();
BEGIN
  SELECT * INTO v FROM verifications WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
  IF NOT FOUND THEN RETURN 'not_found'; END IF;
  PERFORM 1 FROM subscribers
    WHERE tenant_id = v_tenant AND subscriber_id = v.subscriber_id FOR NO KEY UPDATE;
  SELECT * INTO v FROM verifications WHERE tenant_id = v_tenant AND verification_id = p_verification_id FOR UPDATE;
  -- only a verification still in progress can be queued; a finished one is never reopened
  IF v.status NOT IN ('checking_network','code_available','code_sent') THEN RETURN 'invalid_state'; END IF;
  IF v.possession <> 'verified' THEN RETURN 'possession_not_proven'; END IF;
  IF v.oldest_observed_at IS NULL THEN RETURN 'observation_missing'; END IF;
  IF v.sim_swap_state = 'detected' OR remembered_swap_applies(p_verification_id) THEN
    UPDATE verifications SET status = 'denied', decision = 'deny', system_decision = 'deny', decision_source = 'policy',
      decision_reasons = decision_reasons || 'sim_swap_detected'::text,
      completed_at = clock(), phone_ciphertext = NULL
      WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
    RETURN 'denied';
  END IF;
  until_at := least(t + least(coalesce(p_max_wait, interval '20 minutes'), interval '20 minutes'),
                    v.oldest_observed_at + interval '25 minutes',
                    v.txn_expires_at - interval '5 minutes');
  IF until_at <= t THEN
    UPDATE verifications SET status = 'expired', decision = 'deny', system_decision = 'manual_review',
      decision_source = 'review_timeout',
      completed_at = clock(), phone_ciphertext = NULL
      WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
    RETURN 'expired';
  END IF;
  PERFORM pg_advisory_xact_lock(hashtextextended('review:' || v_tenant, 0));
  SELECT max_pending_reviews INTO cap FROM tenants WHERE tenant_id = v_tenant;
  -- tenant cap and every share are read and the case inserted under this one lock (read committed)
  SELECT count(*), count(*) FILTER (WHERE w.initiator_ref = v.initiator_ref),
         count(*) FILTER (WHERE w.session_binding = v.session_binding),
         count(*) FILTER (WHERE w.end_user_ip_hmac = v.end_user_ip_hmac)
    INTO waiting, by_initiator, by_session, by_address
    FROM review_cases r JOIN verifications w USING (tenant_id, verification_id)
   WHERE r.tenant_id = v_tenant AND r.state = 'pending' AND r.expires_at > clock();
  IF p_full OR waiting >= cap OR (v.initiator_ref NOT LIKE 'svc:%' AND by_initiator >= 4)
     OR by_session >= 4 OR by_address >= 10 THEN
    UPDATE verifications SET status = 'unavailable', completed_at = clock(), phone_ciphertext = NULL,
      decision_reasons = decision_reasons || 'review_queue_full'::text
      WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
    INSERT INTO alarms (tenant_id, kind) VALUES (v_tenant, 'review_queue_full')
      ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO UPDATE SET last_at = clock();
    RETURN 'queue_full';
  END IF;
  UPDATE verifications SET status = 'manual_review', decision = 'manual_review',
    system_decision = 'manual_review', decision_source = 'policy', phone_ciphertext = NULL
    WHERE tenant_id = v_tenant AND verification_id = p_verification_id;
  INSERT INTO review_cases (tenant_id, verification_id, possession, sim_swap_state, requested_at, expires_at)
    VALUES (v_tenant, p_verification_id, v.possession, v.sim_swap_state, t, until_at);
  INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id, case_version, detail)
    VALUES (v_tenant, 'system', 'policy', 'review.queued', p_verification_id, 1, jsonb_build_object(
      'to', 'pending', 'policy_version', v.policy_version, 'reason_codes', to_jsonb(v.decision_reasons)));
  INSERT INTO outbox (tenant_id, kind, ref_id) VALUES (v_tenant, 'review_event', p_verification_id || ':1');
  IF (waiting + 1) * 2 >= cap THEN
    INSERT INTO alarms (tenant_id, kind) VALUES (v_tenant, 'review_queue_half')
      ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO NOTHING;
  END IF;
  RETURN 'queued';
END $$;
REVOKE ALL ON FUNCTION queue_review(text, interval, boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION queue_review(text, interval, boolean) TO tg_app;

-- Sweeper: one case per transaction, same lock order as every other writer.
CREATE FUNCTION expire_review(p_tenant text, p_verification_id text) RETURNS boolean
LANGUAGE plpgsql SET search_path = tg, pg_temp AS $$
DECLARE
  sid uuid;
  ver int;
BEGIN
  SELECT subscriber_id INTO sid FROM verifications WHERE tenant_id = p_tenant AND verification_id = p_verification_id;
  PERFORM 1 FROM subscribers WHERE tenant_id = p_tenant AND subscriber_id = sid FOR NO KEY UPDATE;
  PERFORM 1 FROM verifications WHERE tenant_id = p_tenant AND verification_id = p_verification_id FOR UPDATE;
  UPDATE review_cases SET state = 'expired', version = version + 1, decided_at = clock()
    WHERE tenant_id = p_tenant AND verification_id = p_verification_id AND state = 'pending'
      AND expires_at <= clock()
    RETURNING version INTO ver;
  IF NOT FOUND THEN RETURN false; END IF;
  UPDATE verifications SET status = 'expired', decision = 'deny', decision_source = 'review_timeout',
    decision_reasons = decision_reasons || 'review_expired'::text, completed_at = clock()
    WHERE tenant_id = p_tenant AND verification_id = p_verification_id;
  INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id, case_version)
    VALUES (p_tenant, 'system', 'sweeper', 'review.expired', p_verification_id, ver);
  INSERT INTO outbox (tenant_id, kind, ref_id) VALUES (p_tenant, 'review_event', p_verification_id || ':' || ver);
  RETURN true;
END $$;
REVOKE ALL ON FUNCTION expire_review(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION expire_review(text, text) TO tg_worker;

-- Remember a detection and close what it affects. p_observed_at is when the provider observed it; the result
-- does not depend on the order in which results arrive.
CREATE FUNCTION record_sim_swap(p_subscriber uuid, p_observed_at timestamptz,
                                p_swapped_at timestamptz DEFAULT NULL) RETURNS int
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  v_tenant text := current_tenant();
  m subscribers%ROWTYPE;
  span interval;
  o timestamptz;
  d timestamptz;
  swapped timestamptz;
  undated timestamptz;
  dated_at timestamptz;
  ids text[];
BEGIN
  SELECT * INTO m FROM subscribers WHERE tenant_id = v_tenant AND subscriber_id = p_subscriber FOR NO KEY UPDATE;
  IF NOT FOUND THEN RETURN 0; END IF;
  SELECT make_interval(hours => sim_swap_window_hours) INTO span FROM tenants WHERE tenant_id = v_tenant;
  o := least(coalesce(p_observed_at, clock()), clock());
  d := CASE WHEN p_swapped_at IS NOT NULL THEN least(p_swapped_at, o) END;
  IF o < m.sim_swap_cleared_at THEN RETURN 0; END IF;       -- a later clean result already answered it
  IF d + span < clock() THEN RETURN 0; END IF;    -- outside the window: changes and closes nothing
  IF o <= m.sim_swap_until OR m.sim_swap_until IS NULL THEN  -- otherwise the old window ended: start afresh
    swapped := m.sim_swap_swapped_at;
    undated := m.sim_swap_undated_since;
    dated_at := m.sim_swap_dated_at;
  END IF;
  IF d IS NOT NULL THEN dated_at := greatest(dated_at, o); END IF;
  swapped := greatest(swapped, d);                                          -- newest known date
  undated := CASE WHEN swapped IS NULL THEN least(undated, o) END;          -- first undated detection
  UPDATE subscribers SET sim_swap_swapped_at = swapped, sim_swap_undated_since = undated,
      sim_swap_dated_at = dated_at, sim_swap_observed_at = greatest(sim_swap_observed_at, o), sim_swap_until = coalesce(swapped, undated) + span
    WHERE tenant_id = v_tenant AND subscriber_id = p_subscriber;

  -- lock the number's verifications first, so later statements see any issue or use that committed meanwhile
  PERFORM 1 FROM verifications WHERE tenant_id = v_tenant AND subscriber_id = p_subscriber
    ORDER BY verification_id FOR UPDATE;
  WITH closed AS (
    UPDATE review_cases c SET state = 'closed', version = c.version + 1, decided_at = clock()
    FROM verifications v
    WHERE c.tenant_id = v_tenant AND c.state = 'pending' AND v.tenant_id = c.tenant_id
      AND v.verification_id = c.verification_id AND v.subscriber_id = p_subscriber
    RETURNING c.verification_id, c.version)
  , logged AS (
    INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id, case_version)
    SELECT v_tenant, 'system', 'policy', 'review.closed_sim_swap', verification_id, version FROM closed)
  SELECT coalesce(array_agg(verification_id), '{}') INTO ids FROM closed;
  UPDATE verifications SET status = 'denied', decision = 'deny', decision_source = 'policy',
    completed_at = clock(), collect_by = NULL
    WHERE tenant_id = v_tenant AND verification_id = ANY (ids);
  UPDATE verifications v SET evidence_blocked_at = coalesce(evidence_blocked_at, clock()), collect_by = NULL
    WHERE v.tenant_id = v_tenant AND v.subscriber_id = p_subscriber AND v.decision = 'allow'
      AND NOT EXISTS (SELECT 1 FROM evidence_issues e WHERE e.tenant_id = v.tenant_id
                      AND e.verification_id = v.verification_id AND e.consumed_at IS NOT NULL);
  RETURN cardinality(ids);
END $$;
REVOKE ALL ON FUNCTION record_sim_swap(uuid, timestamptz, timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION record_sim_swap(uuid, timestamptz, timestamptz) TO tg_app;

-- A clean result covering the window clears detections observed before it. Returns true if none remains.
CREATE FUNCTION record_no_sim_swap(p_subscriber uuid, p_observed_at timestamptz, p_window_hours int)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  v_tenant text := current_tenant();
  m subscribers%ROWTYPE;
  hours int;
  o timestamptz;
  swapped timestamptz;
  undated timestamptz;
BEGIN
  SELECT * INTO m FROM subscribers WHERE tenant_id = v_tenant AND subscriber_id = p_subscriber FOR NO KEY UPDATE;
  IF NOT FOUND THEN RETURN false; END IF;
  SELECT sim_swap_window_hours INTO hours FROM tenants WHERE tenant_id = v_tenant;
  IF p_window_hours IS NULL OR p_window_hours < hours THEN RETURN false; END IF;  -- narrower: no answer
  o := least(coalesce(p_observed_at, clock()), clock());
  IF m.sim_swap_observed_at IS NULL OR o > m.sim_swap_observed_at THEN
    UPDATE subscribers SET sim_swap_swapped_at = NULL, sim_swap_undated_since = NULL, sim_swap_observed_at = NULL,
        sim_swap_dated_at = NULL, sim_swap_until = NULL, sim_swap_cleared_at = greatest(sim_swap_cleared_at, o)
      WHERE tenant_id = v_tenant AND subscriber_id = p_subscriber;
    RETURN true;
  END IF;
  -- A detection at the same time or later stays. What was seen before this clean result is dropped.
  swapped := CASE WHEN m.sim_swap_dated_at >= o THEN m.sim_swap_swapped_at END;
  undated := CASE WHEN swapped IS NOT NULL THEN NULL
                  WHEN m.sim_swap_undated_since >= o THEN m.sim_swap_undated_since
                  ELSE m.sim_swap_observed_at END;
  UPDATE subscribers SET sim_swap_cleared_at = greatest(sim_swap_cleared_at, o), sim_swap_swapped_at = swapped,
      sim_swap_dated_at = CASE WHEN swapped IS NOT NULL THEN sim_swap_dated_at END, sim_swap_undated_since = undated,
      sim_swap_until = coalesce(swapped, undated) + make_interval(hours => hours)
    WHERE tenant_id = v_tenant AND subscriber_id = p_subscriber;
  RETURN false;
END $$;
REVOKE ALL ON FUNCTION record_no_sim_swap(uuid, timestamptz, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION record_no_sim_swap(uuid, timestamptz, int) TO tg_app;

-- How long until a spend window has room for p_amount, NULL if it has now. A NULL tenant or country means all.
CREATE FUNCTION spend_wait(p_tenant text, p_country text, p_window interval, p_cap bigint, p_amount int,
                           p_at timestamptz) RETURNS interval
LANGUAGE plpgsql SET search_path = tg, pg_temp AS $$
DECLARE
  total bigint;
  first_free timestamptz;
BEGIN
  SELECT coalesce(sum(amount_minor), 0) INTO total FROM spend WHERE state <> 'released' AND at > p_at - p_window
    AND (p_tenant IS NULL OR tenant_id = p_tenant) AND (p_country IS NULL OR country = p_country);
  IF total + p_amount <= p_cap THEN RETURN NULL; END IF;
  IF p_amount > p_cap THEN RETURN p_window; END IF;  -- it never fits: ask again a window later
  SELECT min(x.at) INTO first_free FROM (
    SELECT at, sum(amount_minor) OVER (ORDER BY at) AS freed FROM spend WHERE state <> 'released'
      AND at > p_at - p_window AND (p_tenant IS NULL OR tenant_id = p_tenant)
      AND (p_country IS NULL OR country = p_country)) x
   WHERE x.freed >= total + p_amount - p_cap;
  RETURN first_free + p_window - p_at;
END $$;
REVOKE ALL ON FUNCTION spend_wait(text, text, interval, bigint, int, timestamptz) FROM PUBLIC;

-- Reserve money before dispatch. Locking the global row, then the tenant row, serialises reservations. Returns
-- nothing when the money fits (and, with p_commit, is reserved); otherwise each cap in the way with its wait, or
-- 'kill_switch' with none. Alarms open at 50% and 80% of the tenant's two caps and of the global cap.
CREATE FUNCTION reserve_spend(p_operation uuid, p_country text, p_amount int, p_commit boolean)
RETURNS TABLE (scope text, wait interval) LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
#variable_conflict use_column
DECLARE
  v_tenant text := current_tenant();
  g budgets%ROWTYPE;
  b budgets%ROWTYPE;
  t timestamptz;
  c record;
  w interval;
  total bigint;
  blocked boolean := false;
BEGIN
  IF v_tenant IS NULL OR p_amount <= 0 THEN scope := 'kill_switch'; RETURN NEXT; RETURN; END IF;
  SELECT * INTO g FROM budgets WHERE budget_id = '*' FOR UPDATE;
  IF NOT FOUND OR g.kill_switch THEN scope := 'kill_switch'; RETURN NEXT; RETURN; END IF;
  SELECT * INTO b FROM budgets WHERE budget_id = v_tenant FOR UPDATE;
  IF NOT FOUND OR b.kill_switch THEN scope := 'kill_switch'; RETURN NEXT; RETURN; END IF;
  t := clock();   -- taken after the locks, so windows include every earlier reservation
  FOR c IN SELECT * FROM (VALUES
      ('tenant', v_tenant, NULL::text, interval '24 hours', b.daily_cap_minor),
      ('tenant', v_tenant, NULL, interval '1 hour', b.daily_cap_minor / 10),
      ('global', NULL, NULL, interval '24 hours', g.daily_cap_minor),
      ('destination', v_tenant, p_country, interval '24 hours', b.daily_cap_minor * b.country_share_percent / 100),
      ('destination', v_tenant, p_country, interval '1 hour', b.daily_cap_minor / 10 * b.country_share_percent / 100)
    ) u(scope, tenant, country, span, cap) LOOP
    w := spend_wait(c.tenant, c.country, c.span, c.cap, p_amount, t);
    IF w IS NOT NULL THEN
      blocked := true;
      scope := c.scope; wait := w;
      RETURN NEXT;
    END IF;
  END LOOP;
  IF blocked OR NOT p_commit THEN RETURN; END IF;
  INSERT INTO spend (tenant_id, operation_id, country, amount_minor, at)
    VALUES (v_tenant, p_operation, p_country, p_amount, t);
  FOR c IN SELECT * FROM (VALUES
      (v_tenant, v_tenant, 'spend_24h', interval '24 hours', b.daily_cap_minor),
      (v_tenant, v_tenant, 'spend_1h', interval '1 hour', b.daily_cap_minor / 10),
      ('*', NULL, 'spend_24h', interval '24 hours', g.daily_cap_minor)) u(owner, tenant, kind, span, cap) LOOP
    SELECT coalesce(sum(amount_minor), 0) INTO total FROM spend WHERE state <> 'released' AND at > t - c.span
      AND (c.tenant IS NULL OR tenant_id = c.tenant);
    INSERT INTO alarms (tenant_id, kind) SELECT c.owner, c.kind || '_' || p FROM unnest(ARRAY[50, 80]) p
      WHERE total * 100 >= c.cap * p
      ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO NOTHING;
  END LOOP;
END $$;
REVOKE ALL ON FUNCTION reserve_spend(uuid, text, int, boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION reserve_spend(uuid, text, int, boolean) TO tg_app;
CREATE INDEX q_spend_global ON spend (at) WHERE state <> 'released';

-- Automatic destination velocity block (contract, "Anti-enumeration and SMS pumping"): returns how long sends to
-- this prefix stay blocked, or NULL. A prefix is blocked for 1 h when sends to it rise suddenly, or when too few
-- of the codes sent to it are ever used. Starting values, untested. A refusal never extends a block.
CREATE FUNCTION destination_block(p_prefix bytea) RETURNS interval
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  v_tenant text := current_tenant();
  cfg tenants%ROWTYPE;
  t timestamptz := clock();
  until_at timestamptz;
  recent int; earlier int; matured int; used int;
BEGIN
  SELECT blocked_until INTO until_at FROM cooldowns WHERE tenant_id = v_tenant AND scope = 'destination'
    AND limit_key = p_prefix AND blocked_until > t;
  IF FOUND THEN RETURN until_at - t; END IF;
  SELECT * INTO cfg FROM tenants WHERE tenant_id = v_tenant;
  SELECT count(*) FILTER (WHERE at > t - interval '10 minutes'),
         count(*) FILTER (WHERE at <= t - interval '10 minutes') INTO recent, earlier
    FROM limit_events WHERE tenant_id = v_tenant AND scope = 'dest_send' AND limit_key = p_prefix
     AND at > t - interval '24 hours';
  -- codes live 5 minutes, so an older one that was not used never will be
  SELECT count(*), count(c.consumed_at) INTO matured, used
    FROM limit_events e JOIN code_sends c ON c.tenant_id = e.tenant_id AND c.operation_id = e.ref
   WHERE e.tenant_id = v_tenant AND e.scope = 'dest_send' AND e.limit_key = p_prefix
     AND e.at > t - interval '65 minutes' AND e.at <= t - interval '5 minutes';
  IF NOT (recent >= cfg.velocity_rise_floor AND recent * 144 >= cfg.velocity_rise_factor * earlier)
     AND NOT (matured >= cfg.velocity_min_sends AND used * 100 < matured * cfg.velocity_min_completion_percent) THEN
    RETURN NULL;
  END IF;
  INSERT INTO cooldowns (tenant_id, scope, limit_key, blocked_until) VALUES (v_tenant, 'destination', p_prefix,
      t + interval '1 hour')
    ON CONFLICT (tenant_id, scope, limit_key) DO UPDATE SET blocked_until = excluded.blocked_until;
  INSERT INTO alarms (tenant_id, kind) VALUES (v_tenant, 'destination_velocity')
    ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO NOTHING;
  RETURN interval '1 hour';
END $$;
REVOKE ALL ON FUNCTION destination_block(bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION destination_block(bytea) TO tg_app;

-- Monthly audit partitions exist two months ahead; the sweeper calls this, having no right to create tables.
CREATE FUNCTION ensure_audit_partitions() RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  month date;
BEGIN
  FOR i IN 0 .. 2 LOOP
    month := date_trunc('month', clock() AT TIME ZONE 'UTC') + make_interval(months => i);
    BEGIN
      EXECUTE format('CREATE TABLE IF NOT EXISTS tg.%I PARTITION OF tg.audit_events FOR VALUES FROM (%L) TO (%L)',
        'audit_events_' || to_char(month, 'YYYY_MM'), month::text || ' 00:00+00',
        (month + interval '1 month')::date::text || ' 00:00+00');
    EXCEPTION WHEN duplicate_table OR unique_violation THEN NULL;  -- another replica made it
      WHEN check_violation THEN  -- rows for that month already sit in the default partition
        INSERT INTO alarms (tenant_id, kind) VALUES ('*', 'audit_default_partition')
          ON CONFLICT (tenant_id, kind) WHERE cleared_at IS NULL DO NOTHING;
    END;
  END LOOP;
END $$;
REVOKE ALL ON FUNCTION ensure_audit_partitions() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ensure_audit_partitions() TO tg_worker;

-- The global spend cap is never below the tenants' caps together, whoever changes a cap. Judged at commit, so one
-- transaction may change several. The advisory lock makes concurrent changes see each other.
CREATE FUNCTION global_cap_covers() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  global bigint;
BEGIN
  PERFORM pg_advisory_xact_lock(hashtextextended('budget-caps', 0));
  SELECT daily_cap_minor INTO global FROM budgets WHERE budget_id = '*';
  IF FOUND AND global < (SELECT coalesce(sum(daily_cap_minor), 0) FROM budgets WHERE budget_id <> '*') THEN
    RAISE EXCEPTION 'the global spend cap is lower than the tenant caps together' USING ERRCODE = 'check_violation';
  END IF;
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER budgets_global_covers AFTER INSERT OR UPDATE ON budgets
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION global_cap_covers();

-- Operators: every change is audited, and disabling one ends all their sessions at once.
CREATE FUNCTION operator_changed() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
BEGIN
  IF NEW.disabled_at IS NOT NULL THEN
    UPDATE operator_sessions SET revoked_at = clock()
      WHERE tenant_id = NEW.tenant_id AND operator_id = NEW.operator_id AND revoked_at IS NULL;
  END IF;
  INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id, detail)
    VALUES (NEW.tenant_id, 'admin', session_user, 'operator.set', NEW.operator_id,
            jsonb_build_object('role', NEW.role, 'disabled', NEW.disabled_at IS NOT NULL));
  RETURN NEW;
END $$;
CREATE TRIGGER operators_changed AFTER INSERT OR UPDATE ON operators
  FOR EACH ROW EXECUTE FUNCTION operator_changed();

-- Operator sign-in and sessions run before a tenant is known, through these functions only. No request role reads
-- the tables. A state and a session token are stored only as keyed hashes.
CREATE FUNCTION oidc_begin(p_state bytea, p_nonce text, p_verifier text, p_fresh boolean, p_redirect text)
RETURNS void LANGUAGE sql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
  INSERT INTO oidc_states (state_hmac, nonce, pkce_verifier, fresh_login, created_at, redirect_uri, expires_at)
  VALUES (p_state, p_nonce, p_verifier, p_fresh, clock(), p_redirect, clock() + interval '10 minutes') $$;

-- A state is taken once: whatever comes of the sign-in, it is gone.
CREATE FUNCTION oidc_take(p_state bytea)
RETURNS TABLE (nonce text, pkce_verifier text, fresh_login boolean, created_at timestamptz, redirect_uri text,
               expired boolean)
LANGUAGE sql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
  DELETE FROM oidc_states s WHERE s.state_hmac = p_state
  RETURNING s.nonce, s.pkce_verifier, s.fresh_login, s.created_at, s.redirect_uri, s.expires_at <= clock() $$;

-- False for an account that is not a provisioned, active operator of an active tenant.
CREATE FUNCTION operator_sign_in(p_issuer text, p_subject text, p_token bytea, p_auth_time timestamptz)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  o operators%ROWTYPE;
BEGIN
  SELECT * INTO o FROM operators WHERE idp_issuer = p_issuer AND idp_subject = p_subject FOR SHARE;
  IF NOT FOUND OR o.disabled_at IS NOT NULL
     OR EXISTS (SELECT 1 FROM tenants WHERE tenant_id = o.tenant_id AND disabled_at IS NOT NULL) THEN
    RETURN false;
  END IF;
  INSERT INTO operator_sessions (token_hmac, tenant_id, operator_id, auth_time, created_at, last_seen_at, ends_at)
    VALUES (p_token, o.tenant_id, o.operator_id, p_auth_time, clock(), clock(), clock() + interval '8 hours');
  INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id)
    VALUES (o.tenant_id, 'operator', o.operator_id, 'operator.signed_in', o.operator_id);
  RETURN true;
END $$;

-- The live session of a token, with the operator's role as it is now. p_touch counts the call as activity.
CREATE FUNCTION operator_session(p_token bytea, p_touch boolean)
RETURNS TABLE (tenant_id text, operator_id text, display_name text, role text, tenant_user_ref text,
               auth_time timestamptz, last_seen_at timestamptz, ends_at timestamptz, at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
#variable_conflict use_column
DECLARE
  t timestamptz := clock();
BEGIN
  IF p_touch THEN
    UPDATE operator_sessions s SET last_seen_at = t WHERE s.token_hmac = p_token AND s.revoked_at IS NULL
      AND s.ends_at > t AND s.last_seen_at > t - interval '15 minutes';
  END IF;
  RETURN QUERY SELECT o.tenant_id, o.operator_id, o.display_name, o.role, o.tenant_user_ref, s.auth_time,
      s.last_seen_at, s.ends_at, t
    FROM operator_sessions s JOIN operators o USING (tenant_id, operator_id) JOIN tenants n USING (tenant_id)
   WHERE s.token_hmac = p_token AND s.revoked_at IS NULL AND s.ends_at > t
     AND s.last_seen_at > t - interval '15 minutes' AND o.disabled_at IS NULL AND n.disabled_at IS NULL;
END $$;

-- Inside a transaction that changes something: is the session still live? The operator and session rows stay
-- locked, so that a sign-out or a disabling waits for this transaction or is seen by it.
CREATE FUNCTION operator_hold(p_token bytea) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
BEGIN
  PERFORM 1 FROM operators o JOIN operator_sessions s USING (tenant_id, operator_id)
    WHERE s.token_hmac = p_token AND o.tenant_id = current_tenant() AND o.disabled_at IS NULL FOR SHARE OF o;
  IF NOT FOUND THEN RETURN false; END IF;
  PERFORM 1 FROM operator_sessions WHERE token_hmac = p_token AND revoked_at IS NULL AND ends_at > clock()
    AND last_seen_at > clock() - interval '15 minutes' FOR SHARE;
  RETURN FOUND;
END $$;

CREATE FUNCTION operator_sign_out(p_token bytea) RETURNS boolean
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
DECLARE
  s operator_sessions%ROWTYPE;
BEGIN
  UPDATE operator_sessions SET revoked_at = clock() WHERE token_hmac = p_token AND revoked_at IS NULL
    AND ends_at > clock() AND last_seen_at > clock() - interval '15 minutes' RETURNING * INTO s;
  IF NOT FOUND THEN RETURN false; END IF;
  INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id)
    VALUES (s.tenant_id, 'operator', s.operator_id, 'operator.signed_out', s.operator_id);
  RETURN true;
END $$;

REVOKE ALL ON FUNCTION oidc_begin(bytea, text, text, boolean, text), oidc_take(bytea),
  operator_sign_in(text, text, bytea, timestamptz), operator_session(bytea, boolean), operator_hold(bytea),
  operator_sign_out(bytea) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION oidc_begin(bytea, text, text, boolean, text), oidc_take(bytea),
  operator_sign_in(text, text, bytea, timestamptz), operator_session(bytea, boolean), operator_hold(bytea),
  operator_sign_out(bytea) TO tg_app;
```

`mock` is created only where providers are simulated; a production migration leaves it out, with its grants,
policy and indexes. That is the database half of keeping readable codes out of production.

## 3. Tenant isolation and privileges

Each API request runs in a transaction that starts with `SET LOCAL app.tenant_id = '<tenant from credential>'`.
`SET LOCAL` ends with the transaction, so a pooled connection carries nothing over. Policies compare every row's
`tenant_id` to it; with no setting, nothing is visible and nothing can be written. Composite keys include
`tenant_id`, so a row cannot reference another tenant's row. Audience binding is checked by the application.

Authentication happens before the tenant is known: `auth_api_key` is the one narrow door written here. Operator
session, OpenID state and adapter callback lookups need the same kind of function; they are not written.
`SECURITY DEFINER` functions run as `tg_owner`, which bypasses row-level security, so each takes the tenant from
the setting and filters every statement by it. `PUBLIC` cannot execute them. `tg_worker`, `tg_archiver` and
`tg_admin` bypass row-level security by role: their credentials are as sensitive as the database itself.

### 3.1 What a request may change (`tg_app`)

| Table | Direct writes | Why | Not allowed, and done by |
|---|---|---|---|
| `subscribers` | insert id; update `last_seen_at`, `has_verification` | first sight of a number | SIM swap memory: `record_sim_swap`, `record_no_sim_swap` |
| `subscriber_lookups`, `pairwise_subjects` | insert | new number, key re-version, new audience | change or delete |
| `verifications` | insert; update flow columns | the policy engine lives in the application | approve, queue, expire a review, rewrite a queued or finished row, lift a block (trigger); identity and transaction columns (no privilege) |
| `code_sends` | insert; update `superseded_at` | a new send replaces the old | state and provider reference: dispatcher; attempts and consumption: `submit_code` |
| `evidence_issues` | insert; update `superseded_at`, `consumed_at` | issue and online verify | unsetting either mark (trigger) |
| `outbox` | insert | send and event rows | claim and complete: dispatcher |
| `idempotency` | insert; update and delete while `in_progress` | claim, take over, store, release | touching a finished record (restrictive policy) |
| `limit_events` | insert scope, key and ref | every counted limit | delete, back-date |
| `audit_events` | insert, without id or time | evidence, sign-in, checks | update, delete |
| `callback_events`, `mock.demo_messages` | insert | dedupe; mock inbox | - |
| `review_cases`, `review_reasons` | none | - | `queue_review`, `decide_review`, `record_sim_swap`, sweeper |
| `cooldowns` | none (read) | - | `submit_code`, `destination_block` |
| `rate_buckets`, `code_stats`, `attack_modes`, `alarms` | none | - | `take_rate`, `under_attack`, `submit_code`, `reserve_spend`, `destination_block`, sweeper |
| `spend` | none | - | `reserve_spend`; settling a reservation: the worker role |
| `budgets`, `prices`, `tenants`, `audiences`, `policies`, `operators` | none (read) | - | administrator |

**Administrator path.** Budgets, the kill switch, prices, tenants, keys, policies and operators are changed only
by the CLI connecting as `tg_admin`. Every insert or update of a budget writes an audit row (trigger); the CLI
writes one for its other changes. The global kill switch is `UPDATE tg.budgets SET kill_switch = true WHERE
budget_id = '*'`.

**What this does not stop.** A compromised core can still do what the functions and the application do: allow a
verification still in progress, call `decide_review` naming any reviewer, call `record_no_sim_swap`, reserve a
spend amount it chooses, issue evidence with its signing key. The privileges stop a stray or injected statement
from skipping the rules; they are not a boundary against the process that enforces them.

## 4. Numbers and codes

| Data | Form | Lives |
|---|---|---|
| Phone number, lookup | `HMAC-SHA-256(k, E.164)` with `k` derived per tenant and key version | subscriber retention |
| Phone number, to send | AES-256-GCM, key version stored, tenant and verification id as associated data | until the flow ends or the verification expires |
| One-time code | HMAC over tenant, verification, subscriber, transaction digest and code | with the send row |
| Code awaiting dispatch | AES-256-GCM | only while `code_sends.state = 'pending'` (constraint) |
| Demo message | clear, in `mock` | 10 minutes, mock only |

Keys live outside the database (architecture §9). HMAC key rotation: new rows use the newest version, lookups
try every live version, a hit under an old one adds a row for the new version, and a version is removed only
after the longest subscriber retention. Removing it earlier would forget cooldowns and detections.

`csrf_token` is not stored: it is an HMAC of the session token, so reading the current session can return it.

## 5. Concurrency

### 5.1 Attempt counting (`submit_code`)

`submit_code(verification, code_hmac, initiator, session, address, max)` runs in the request transaction, after
the application has locked the subscriber row and the sources and checked every cooldown and the limit of 30
submissions per address in 10 minutes. It serialises every submission for one number across verifications and
replicas, counts a wrong code against the number and against each source, and starts the cooldowns, their
repeats and elevated mode. On `correct` the caller applies policy before commit. The code HMAC is computed by the
application; the function never sees a code. The caller can lower the threshold but not raise it, and cannot
change a window. Still to write: the provider-checked path, which reserves an attempt before the provider call
and settles it afterwards.

### 5.2 Review (`queue_review`, `decide_review`, `expire_review`)

`queue_review` accepts only a verification still in progress with proven possession and an observation time. It
denies on a detection, expires a case that would already be out of time, and admits under one per-tenant lock:
the tenant cap (`tenants.max_pending_reviews`, 20), 4 per `initiator_ref` (not for `svc:`), 4 per
`session_binding` and 10 per `end_user_ip`. A case counts while it is `pending` and `expires_at` is later than
database time, so an expired case frees its place before the sweeper runs. Every refusal looks the same
(`queue_full`). The application raises the alarms (contract, *Queue cap*).

`decide_review` checks role, self-review, state, expiry, version, possession, detection and observation time,
then writes case, verification, reason, audit row and outbox row together. Approval is refused at or after
`expires_at`. `collect_by` is 30 minutes after `oldest_observed_at`, never after the transaction expires. A
queued or approved verification must have `oldest_observed_at` (constraint); without it `queue_review` returns
`observation_missing` and nothing changes, which the application answers as `internal_error`.

The application judges the reason before calling `decide_review` or blocking (contract, `ReviewReason`; shared
examples in `docs/examples/review-reasons.json`) and stores it trimmed; the column's length check is only a
backstop. Operator role and `disabled_at` are read on every request: a disabled operator's sessions all answer
as absent, a lowered role keeps its session with the new rights.

Constraints back two rules that must survive a code bug: a case requires `possession = 'verified'` and forbids a
detected SIM swap, and a case that has left `pending` cannot change.

The sweeper takes candidates from `q_review_expiry` and calls `expire_review` once per case, each in its own
transaction.

### 5.3 SIM swap memory

Stored against the subscriber, which is found by keyed HMAC: the newest known swap date
(`sim_swap_swapped_at`), else the first detection (`sim_swap_undated_since`), the latest detection time, the
latest observation that carried a date, the latest clean result time and `sim_swap_until`. Never the number. `record_sim_swap` and `record_no_sim_swap`
take the provider's observation time, so results arriving late or together end in the same state; at equal
times the detection wins. `remembered_swap_applies` is the one test of the memory, used by `queue_review`,
`decide_review`, the send path and the automatic `allow`, after the verification's signals are written and with
the subscriber row already locked:

```sql
-- q_remembered_swap: lock first, then SELECT tg.remembered_swap_applies($2)
SELECT 1 FROM tg.subscribers WHERE tenant_id = $1 AND subscriber_id = $2 FOR NO KEY UPDATE;
```

Every check result is recorded, also from the standalone check, which creates the subscriber row if there is
none; otherwise a late detection could follow a clean result it should lose to. `record_sim_swap` also closes
waiting cases and blocks evidence that has not been consumed, in the same transaction. If a tenant's window
changes, the same administrator command sets `sim_swap_until` to the stored date plus the new window; what was
already purged does not come back.

Purge (sweeper): the memory once `sim_swap_until` has passed, and the clean result time after one hour (results
older than 30 s are refused as stale).

```sql
-- q_swap_purge
UPDATE tg.subscribers SET sim_swap_swapped_at = NULL, sim_swap_undated_since = NULL,
       sim_swap_dated_at = NULL, sim_swap_observed_at = NULL, sim_swap_until = NULL
 WHERE sim_swap_until < tg.clock();
-- q_cleared_purge
UPDATE tg.subscribers SET sim_swap_cleared_at = NULL
 WHERE sim_swap_cleared_at < tg.clock() - interval '1 hour';
```

### 5.4 Spend (`reserve_spend`)

The dispatch transaction reserves before the outbox row exists. `reserve_spend` locks the global budget row and
then the tenant's, which serialises all reservations: simple and exact. If it becomes a bottleneck, keep
per-tenant locks and reserve global money in blocks. It applies the global 24 h cap, the tenant's 24 h and 1 h
caps (the 1 h cap is a tenth), each country's share of the 24 h cap (`budgets.country_share_percent`, 50) and the
kill switches, raises the 50% and 80% alarms, and answers how long until the amount would fit. A price that is not
in `prices` is refused before anything is reserved.

A reservation becomes `spent` when the provider accepts, `released` when nothing was sent, and stays `reserved`
(counted) when the outcome is unknown. The kill switch is read again in the transaction that marks a send
`sending`.

`destination_block(prefix)` blocks sends to one number range (the number without its last four digits) for a
while when many codes were sent to it and few completed, or when it rises far above its usual rate. The numbers
are in `tenants.velocity_*`; they are starting values and untested against real traffic.

### 5.5 Evidence: issue, block, consume

Each locks the verification row first, which fixes their order, also against `record_sim_swap`. None of them
locks a subscriber or case. Issue signs between the lock and the insert's commit; `jti`, `iat` and `exp` in the
token are those of the row.

```sql
-- q_issue_lock ($1 tenant, $2 verification)
SELECT 1 FROM tg.verifications WHERE tenant_id = $1 AND verification_id = $2 FOR UPDATE;
-- q_issue_insert ($3 jti). No row: refused. The application reads the row to pick the error code.
INSERT INTO tg.evidence_issues (tenant_id, jti, verification_id, issued_at, expires_at)
SELECT v.tenant_id, $3, v.verification_id, t.now, t.now + interval '120 seconds'
  FROM tg.verifications v, (SELECT tg.clock() AS now) t
 WHERE v.tenant_id = $1 AND v.verification_id = $2 AND v.decision = 'allow' AND v.possession = 'verified'
   AND v.evidence_blocked_at IS NULL AND v.collect_by > t.now AND v.txn_expires_at > t.now
   AND v.oldest_observed_at > t.now - interval '30 minutes'
   AND (SELECT count(*) FROM tg.evidence_issues e
         WHERE e.tenant_id = $1 AND e.verification_id = $2) < 3
   AND NOT EXISTS (SELECT 1 FROM tg.evidence_issues e
         WHERE e.tenant_id = $1 AND e.verification_id = $2 AND e.consumed_at IS NOT NULL)
RETURNING jti;
-- q_issue_supersede, only after a row was inserted
UPDATE tg.evidence_issues SET superseded_at = tg.clock()
 WHERE tenant_id = $1 AND verification_id = $2 AND jti <> $3 AND superseded_at IS NULL;

-- q_block_evidence ($3 operator). A repeat changes nothing, so it writes no history.
WITH b AS (
  UPDATE tg.verifications SET evidence_blocked_at = tg.clock(), collect_by = NULL
   WHERE tenant_id = $1 AND verification_id = $2 AND decision_source = 'manual_review' AND decision = 'allow'
     AND evidence_blocked_at IS NULL
  RETURNING tenant_id, verification_id, evidence_blocked_at),
a AS (
  INSERT INTO tg.audit_events (tenant_id, actor_type, actor_id, action, target_id)
  SELECT tenant_id, 'operator', $3, 'evidence.blocked', verification_id FROM b)
SELECT evidence_blocked_at FROM b;
-- q_block_read: the answer, for a first call and a repeat (no time means never approved: invalid_state)
SELECT v.evidence_blocked_at, EXISTS (SELECT 1 FROM tg.evidence_issues e WHERE e.tenant_id = $1
         AND e.verification_id = $2 AND e.consumed_at IS NOT NULL) AS already_consumed
  FROM tg.verifications v WHERE v.tenant_id = $1 AND v.verification_id = $2;

-- q_consume_lock, after signatures and bindings pass
SELECT 1 FROM tg.verifications WHERE tenant_id = $1 AND verification_id = $2 FOR SHARE;
-- q_consume ($2 jti). One row: valid. None: replayed, superseded, blocked or expired.
UPDATE tg.evidence_issues e SET consumed_at = tg.clock()
 WHERE e.tenant_id = $1 AND e.jti = $2 AND e.consumed_at IS NULL AND e.superseded_at IS NULL
   AND e.expires_at > tg.clock()
   AND NOT EXISTS (SELECT 1 FROM tg.verifications v WHERE v.tenant_id = e.tenant_id
                   AND v.verification_id = e.verification_id AND v.evidence_blocked_at IS NOT NULL)
RETURNING e.jti;
```

### 5.6 Idempotency

The rule: **a key is held by one attempt at a time, under a 30 s lease; a retry after the lease has run out
takes the key over and runs the operation again, and every step of the operation that must not happen twice is
found, not repeated.**

A key's row has `owner` (the attempt that holds it), `locked_until` and `ref` (what the operation already made).

1. The claim inserts the row and commits. A second request with the key answers `409 idempotency_in_progress`
   while the lease runs, and `422` if its body differs. A repeat reads the row before it tries to
   insert, so it is told at once, also while the first attempt is writing the row. An operator request marks its
   session as used only if nobody holds that row (migration `0002`): a running decision or block holds it.
2. An operation that is one transaction stores its answer in that transaction (submit a code, issue evidence,
   the end of a start and of a SIM swap check). A crash therefore leaves either both the effect and the answer, or
   neither.
3. An operation that commits something before it ends writes `ref` in that same commit: the verification a start
   created, the send operation a code request reserved, the count of a SIM swap check. A retry that takes over
   resumes from `ref`. It does not create a second verification, count twice or make a second send.
4. A send is never repeated after it may have left. A send found `pending` was never handed to a provider: it is
   marked `not_sent`, its money and counts are given back, and the retry makes a new one. A send found `sending`
   may have reached the provider: it is marked `ambiguous`, stays counted, and the answer says `unknown`.
5. Every write of an attempt names its `owner`. An attempt that was only slow, and lost its key, can store nothing;
   the state changes under it are conditional updates and row locks, so it cannot apply an effect twice either.
6. A `5xx` or `429` answer is not stored: the claim is deleted, or, with a `ref`, its lease is ended so that the
   retry resumes it. `401`, `403` and `404` are not stored.

Why this is safe: (no second send) the only call that leaves the process follows a committed change from
`pending` to `sending`, which succeeds once, and no path goes back; (no second accepted code) acceptance consumes
the code under the subscriber lock in the transaction that stores the answer; (no second evidence) the issue and
the stored token are one transaction. The sweeper settles sends that no retry ever comes back for, after 30 s.

`services/internal/processes` kills the service process at every step of every such operation and retries.

### 5.7 Deadlocks

The lock order above is meant to prevent them. Callers still retry the whole transaction on a deadlock
(`40P01`) or serialisation failure (`40001`), at most three times, then answer `503`. This is safe because no
transaction contains a provider call or other outside effect.

## 6. Outbox and queues

The outbox is the only durable queue. It holds ids, never numbers or codes. A `review_event` refers to
`<verification_id>:<case version>`, one row per change of the case.

```sql
-- q_outbox_claim
UPDATE tg.outbox SET claimed_until = tg.clock() + interval '30 seconds', attempts = attempts + 1
 WHERE outbox_id IN (SELECT outbox_id FROM tg.outbox
   WHERE done_at IS NULL AND available_at <= tg.clock() AND (claimed_until IS NULL OR claimed_until < tg.clock())
   ORDER BY available_at, outbox_id FOR UPDATE SKIP LOCKED LIMIT 10)
RETURNING *;
```

A lease makes delivery at least once. Consumers are safe to repeat: a `send_code` item moves its send from
`pending` to `sending` with a conditional update before calling; finding it `sending` after a crash marks it
`ambiguous` and never calls again. A send whose code or verification has expired is dropped as `not_sent`.
Queues are bounded at the source: per-tenant rate and spend limits bound `send_code` rows, and the application
refuses a send when the tenant already has too many undispatched (proposed 100). Adapter concurrency and
circuit state are in memory in each replica; they are not authoritative and reset on restart.

## 7. Indexes and the queries they serve

| Index | Query |
|---|---|
| `q_latest_verification` | Operator list, newest first: `WHERE tenant_id=$1 AND (created_at, verification_id) < ($2,$3) ORDER BY created_at DESC, verification_id LIMIT $4` |
| `q_review_queue` | Queue, longest waiting: `FROM review_cases WHERE tenant_id=$1 AND state='pending' ORDER BY requested_at`; also the pending count and the shares (`expires_at > tg.clock()`) |
| `q_by_subscriber` | `record_sim_swap`: all verifications of one number |
| `q_live_by_subscriber` | Live verifications of one number: `WHERE tenant_id=$1 AND subscriber_id=$2 AND purpose=$3 AND audience=$4 AND status IN (...)` |
| `q_expire_flows` | Sweeper: `WHERE status IN (...) AND expires_at <= tg.clock()` |
| `q_purge_numbers` | `UPDATE verifications SET phone_ciphertext=NULL WHERE phone_ciphertext IS NOT NULL AND expires_at <= tg.clock()` |
| `q_review_expiry` | `SELECT tenant_id, verification_id FROM review_cases WHERE state='pending' AND expires_at <= tg.clock() LIMIT $1`, then `expire_review` for each |
| `q_swap_purge`, `q_cleared_purge` | Section 5.3 |
| `q_evidence_by_vrf` | Evidence metadata, supersede and the three-issue cap |
| `q_history` | `FROM audit_events WHERE tenant_id=$1 AND target_id=$2 ORDER BY occurred_at DESC` |
| `q_outbox_claim` | Section 6 |
| `q_stuck_sends` | `FROM code_sends WHERE state IN ('pending','sending','ambiguous') AND created_at < tg.clock() - $1` |
| `q_limit_window` | `SELECT count(*), min(at) FROM limit_events WHERE tenant_id=$1 AND scope=$2 AND limit_key=$3 AND at > tg.clock() - $4` |
| `q_spend_window`, `q_spend_global` | `reserve_spend` |
| `q_idem_purge` | `DELETE FROM idempotency WHERE expires_at <= tg.clock()` |
| `q_subscriber_purge` | Retention: idle subscribers |
| `q_demo_inbox`, `q_demo_purge` | `FROM mock.demo_messages WHERE tenant_id=$1 AND verification_id=$2 AND expires_at > tg.clock() ORDER BY sent_at DESC`; purge of expired rows |
| primary and unique keys | Lookup by HMAC, verification, jti, session token, idempotency key, cooldown |

Only the outbox plan was inspected. Check the others with `EXPLAIN (ANALYZE, BUFFERS)` on realistic data in P2.

## 8. Rate-limit state

Every counter is in Postgres, so replicas share it.

- **Number, source and address limits** are exact sliding windows in `limit_events`, counted under the subscriber
  row lock or the advisory lock of the source.
- **Tenant and caller-address request rates** are token buckets (GCRA) in `rate_buckets`, taken by `take_rate`.
  A refused request takes nothing. If the database clock goes back, a bucket further ahead than its burst is
  reset.
- **Cooldowns** are rows with `blocked_until`; a refused call writes nothing and extends nothing.
- A request that hits several limits is checked against all before anything is counted; the longest wait is the
  answer.
- A database failure, also reading or writing a counter, means `503` and no send; no limit fails open. A counter
  table that was emptied, not lost, cannot be told from a quiet day.

## 9. Retention and partitioning

All periods are proposals for the owner (`docs/open-questions.md`).

| Data | Kept | How removed |
|---|---|---|
| Number ciphertext | at most the verification lifetime | set NULL at end of flow; sweeper |
| Code ciphertext | until dispatched | set NULL on leaving `pending` |
| Demo messages | 10 minutes | sweeper; reads already filter on `expires_at` |
| Idempotency | 24 h | batch delete |
| Limit events, code statistics, rate buckets, elevated mode | 25 h | batch delete |
| Cooldowns | 24 h after they end | batch delete |
| Outbox, mock scenarios, cleared alarms | 90 days | batch delete |
| Verifications, sends, evidence records, review cases | 90 days | batch delete, children first |
| Operator reason text | 90 days | `reason = NULL, redacted_at = tg.clock()`; the audit row keeps only the reason id |
| Subscribers and pairwise subjects | 13 months idle, never before `sim_swap_until` | batch delete; afterwards the person gets a new `sub` |
| SIM swap memory | until `sim_swap_until`; clean result time 1 h | set NULL (§5.3) |
| Subscribers with no verification (standalone checks only) | 25 h after last seen, if no memory is held | batch delete |
| Keyed `end_user_ip` | with the verification | batch delete |
| Spend rows | 13 months | batch delete |
| Audit | 13 months online, longer in the archive | owner detaches and drops a monthly partition after checking the archive |

The sweeper expires every second (demo messages with it) and runs the batched deletes every minute. It creates the
audit partitions two months ahead (`ensure_audit_partitions`); detaching and dropping old ones is not built.

Deleting verifications needs review cases removed first, so the sweeper role does both; the final-state trigger
blocks updates, not deletes. Only `audit_events` is partitioned: it is append-only, ages by time and is the one
table where dropping is much cheaper than deleting. Create partitions two months ahead; the default partition
is a safety net and any row in it is an alarm. Partition other tables only if measured vacuum or delete cost
calls for it. Backups contain HMACs, masked numbers and audit rows; their retention must match (not designed).

## 10. Append-only audit

Service roles have `INSERT` and `SELECT` only; a trigger refuses `UPDATE` and `DELETE` even from the owner. The
owner or a superuser can still disable the trigger or drop a partition, so the database alone is not proof. An
export job reads by `event_id` and copies to an archive under another administrator with object lock, and a
daily job compares counts and a chained hash per tenant and day. Identity values can be assigned out of commit
order, so the exporter re-reads a trailing window (5 minutes) instead of trusting the highest id seen. Detail
holds ids and states, never free text or numbers.

As built (`services/internal/audit`): the archive is a second database whose login may only insert and select, and
triggers refuse the rest. Each tenant's entries are chained by a sequence number and a MAC whose key is in neither
database. Instead of daily counts and hashes, the check compares every row, and every review case with its event.
`services/README.md` lists what this cannot detect.

## 11. Monitoring

| Watch | Why | Alarm at (starting values, untested) |
|---|---|---|
| Lock waits and time in `reserve_spend`, `submit_code` | hot rows | p95 over 100 ms |
| `pg_stat_statements` top total and mean time | query regressions | weekly review |
| Sequential scans on the large tables | missing index | any sustained |
| Dead tuples and autovacuum age on `limit_events`, `rate_buckets`, `idempotency`, `outbox`, `verifications` | high churn | dead over 20% |
| Table and index size, bloat | growth | trend |
| Oldest unclaimed outbox item | dispatcher stuck | over 30 s |
| Sends `sending` over 60 s; `ambiguous` count and age | reconciliation | any over 24 h |
| Pending reviews against the cap; `review_queue_full` | provider outage or no reviewer | 50% and any |
| Audit export lag; rows in the default partition; next partition missing | audit integrity | 5 min; any; under 1 month ahead |
| Spend against caps | abuse | 50% and 80% |
| Connections, replication lag, disk, backup age, restore test | operations | per deployment |

Give `limit_events` and `rate_buckets` more aggressive autovacuum settings once load shows what is needed.

## 12. What was run

PostgreSQL 17.10 (Homebrew, macOS arm64), a throwaway cluster. The script takes the schema (section 2) and the
evidence statements (§5.5) from this document, so what ran is what is written here. Application statements ran
through a login role that is a member of `tg_app`, sweeper statements as `tg_worker`, objects owned by the
non-superuser `tg_owner`. 125 checks passed, none failed. The script was temporary and is not in the repository;
P1 should turn it into CI tests.
The table below is that run, on the design draft; `bump_counter` has since been replaced by `take_rate`. What is
tested now is in `services/`.

| Test | Result |
|---|---|
| Schema loads | pass |
| 40 concurrent wrong codes, one number | 4 `code_incorrect`, 1 `attempts_exhausted`, 35 `rate_limited`; a correct code during the cooldown refused; a caller cannot raise the threshold |
| Real queue then two operators at once | one `ok`, one `review_already_decided`; one decision audit row; events `:1` and `:2` |
| `collect_by` | oldest observation + 30 min, never after transaction expiry; no observation time: not queued |
| Constraints | case without possession or with detection, signal change under a case, reopening, `allow` without possession all refused |
| Isolation and audit | other tenant, no tenant, cross-tenant insert, `api_keys`, audit update and delete: nothing visible or refused |
| Budgets | app cannot switch either kill switch; global switch stays on after an attempt; administrator changes audited |
| Direct writes by `tg_app` | 23 attempted bypasses refused (review cases and outcomes, finished rows, collect_by, cooldowns, spend, counters, limit events, attempt count, SIM memory, outbox, lookups, reasons, sweeper function); a finished verification cannot be queued again |
| Queue cap and shares | last tenant place and each last share place contested: exactly one admitted; 40 at once never exceed 20; approval, rejection, closure and expiry each free one place, expiry before the sweep |
| Remembered detection | boundaries of the window for known and unknown dates; older, newer, repeated and late results; 7 kinds of result in every order of every pair and triple end in one state; equal times; purge |
| Evidence | second issue supersedes; 20 concurrent uses, one succeeds; three issues at most; stale or late refused; block, repeat block, block after use; later detection blocks |
| Concurrent writers on one number | 40 rounds of `submit_code` with `queue_review`, `decide_review`, `record_sim_swap`, issue, consume and expiry at once: no deadlock, no other error; afterwards no pending case, no usable unblocked approval or allow, no issue after a block |
| `bump_counter`, idempotency, sweeper expiry, claim plan, spend and demo inbox | pass |

A race test that finds no deadlock does not prove there is none; hence the retry rule (§5.7).

**Since then, in `services/`:** the limits, cooldowns, elevated mode, spend caps and shares, idempotency across
killed processes, tenant separation and retention have Go tests on PostgreSQL 17. **Not run:** the
provider-checked path, audit export, a restore.
