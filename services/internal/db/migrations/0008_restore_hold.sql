-- A restored or emptied database has forgotten what was sent. Sending is then held for 24 h (docs/phase4-design.md f).
-- Additive: an older copy of the service runs beside this, and reserve_spend holds it too.
SET ROLE tg_owner;
SET search_path = tg;

CREATE TABLE counter_state (
  one        boolean PRIMARY KEY DEFAULT true CHECK (one),
  epoch      bigint NOT NULL DEFAULT 0,   -- raised at every detection
  n          bigint NOT NULL DEFAULT 0,   -- raised every second by every copy
  hold_until timestamptz,
  cause      text CHECK (cause IN ('restored','emptied','unknown')),
  resumed_at     timestamptz,
  resumed_reason text          -- the last "counters resume", for counters status
);
INSERT INTO counter_state DEFAULT VALUES;

-- One row dated infinity in each counter table, which no purge or limit query touches. A missing one means the
-- table was emptied or replaced.
CREATE FUNCTION put_counter_markers() RETURNS void LANGUAGE sql SET search_path = tg, pg_temp AS $$
  INSERT INTO limit_events (tenant_id, scope, limit_key, at) SELECT '-', 'marker', ''::bytea, 'infinity'
    WHERE NOT EXISTS (SELECT 1 FROM limit_events WHERE tenant_id = '-' AND at = 'infinity');
  INSERT INTO spend (tenant_id, operation_id, country, amount_minor, state, at)
    VALUES ('-', '00000000-0000-0000-0000-000000000000', '--', 0, 'released', 'infinity') ON CONFLICT DO NOTHING;
  INSERT INTO cooldowns (tenant_id, scope, limit_key, blocked_until) VALUES ('-', 'marker', ''::bytea, 'infinity')
    ON CONFLICT DO NOTHING;
  INSERT INTO idempotency (tenant_id, operation, idem_key, fingerprint, state, owner, expires_at)
    VALUES ('-', 'marker', 'marker', ''::bytea, 'done', 'marker', 'infinity') ON CONFLICT DO NOTHING;
  INSERT INTO code_stats (tenant_id, at, shard, submitted, wrong) VALUES ('-', 'infinity', 0, 0, 0)
    ON CONFLICT DO NOTHING;
  INSERT INTO attack_modes (tenant_id, until) VALUES ('-', 'infinity') ON CONFLICT DO NOTHING;
$$;
SELECT put_counter_markers();

CREATE FUNCTION counters_marked() RETURNS boolean LANGUAGE sql STABLE SET search_path = tg, pg_temp AS $$
  SELECT EXISTS (SELECT 1 FROM limit_events WHERE tenant_id = '-' AND at = 'infinity')
     AND EXISTS (SELECT 1 FROM spend WHERE tenant_id = '-' AND at = 'infinity')
     AND EXISTS (SELECT 1 FROM cooldowns WHERE tenant_id = '-' AND blocked_until = 'infinity')
     AND EXISTS (SELECT 1 FROM idempotency WHERE tenant_id = '-' AND expires_at = 'infinity')
     AND EXISTS (SELECT 1 FROM code_stats WHERE tenant_id = '-' AND at = 'infinity')
     AND EXISTS (SELECT 1 FROM attack_modes WHERE tenant_id = '-' AND until = 'infinity')
$$;

-- One step of a copy's counter loop. p_epoch and p_n are the mark kept outside the database, read before this call
-- and under its lock. A database behind the mark, or a missing marker, is detected here once: the markers are put
-- back, sending is held, operators are signed out, unfinished verifications closed and evidence blocked. p_unknown ("counters resume"
-- only) says that the mark or the state row was lost, so nobody knows how new the database is: that is detected too.
CREATE FUNCTION counter_tick(p_epoch bigint, p_n bigint, p_unknown boolean DEFAULT false)
RETURNS TABLE (epoch bigint, n bigint, detected text, hold_until timestamptz, cause text)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
#variable_conflict use_column
DECLARE
  s counter_state%ROWTYPE;
  why text;
  r record;
BEGIN
  SELECT * INTO s FROM counter_state FOR UPDATE;
  IF NOT FOUND THEN
    IF NOT p_unknown THEN RAISE EXCEPTION 'counter_state has no row' USING ERRCODE = 'no_data_found'; END IF;
    INSERT INTO counter_state DEFAULT VALUES ON CONFLICT DO NOTHING;
    SELECT * INTO s FROM counter_state FOR UPDATE;
  END IF;
  IF p_unknown THEN
    why := 'unknown';
  ELSIF (s.epoch, s.n) < (p_epoch, p_n) THEN
    why := 'restored';
  ELSIF NOT counters_marked() THEN
    why := 'emptied';
  END IF;
  IF why IS NOT NULL THEN
    PERFORM put_counter_markers();
    s.epoch := greatest(s.epoch, p_epoch) + 1;
    s.hold_until := clock() + interval '24 hours';
    s.cause := why;
    UPDATE operator_sessions SET revoked_at = clock() WHERE revoked_at IS NULL;
    UPDATE verifications SET status = 'expired', completed_at = clock(), phone_ciphertext = NULL
      WHERE status IN ('checking_network','code_available','code_sent');
    FOR r IN SELECT tenant_id, verification_id FROM review_cases WHERE state = 'pending' LOOP
      UPDATE review_cases SET expires_at = clock()
        WHERE tenant_id = r.tenant_id AND verification_id = r.verification_id AND expires_at > clock();
      PERFORM expire_review(r.tenant_id, r.verification_id);
    END LOOP;
    -- A verification that ended before the backup may have been blocked, or its evidence used, since: no more evidence
    -- for it, and none already out passes the online check, as after a later SIM swap.
    UPDATE verifications v SET evidence_blocked_at = coalesce(v.evidence_blocked_at, clock()), collect_by = NULL
      WHERE v.collect_by > clock() OR EXISTS (SELECT 1 FROM evidence_issues e WHERE e.tenant_id = v.tenant_id
        AND e.verification_id = v.verification_id AND e.expires_at > clock());
    INSERT INTO audit_events (tenant_id, actor_type, actor_id, action, target_id)
      VALUES ('*', 'system', 'counters', 'counters.hold', why);
  END IF;
  s.n := s.n + 1;
  UPDATE counter_state SET epoch = s.epoch, n = s.n, hold_until = s.hold_until, cause = s.cause;
  RETURN QUERY SELECT s.epoch, s.n, why, CASE WHEN s.hold_until > clock() THEN s.hold_until END,
    CASE WHEN s.hold_until > clock() THEN s.cause END;
END $$;
REVOKE ALL ON FUNCTION put_counter_markers(), counters_marked(), counter_tick(bigint, bigint, boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION counter_tick(bigint, bigint, boolean) TO tg_worker;
GRANT SELECT ON counter_state TO tg_worker;  -- a claim looks at the hold

CREATE OR REPLACE FUNCTION reserve_spend(p_operation uuid, p_country text, p_amount int, p_commit boolean)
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
  -- the restore hold answers like the kill switch; a missing row holds too
  IF NOT EXISTS (SELECT 1 FROM counter_state WHERE hold_until IS NULL OR hold_until <= clock()) THEN
    scope := 'kill_switch'; RETURN NEXT; RETURN;
  END IF;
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

RESET ROLE;
RESET search_path;
