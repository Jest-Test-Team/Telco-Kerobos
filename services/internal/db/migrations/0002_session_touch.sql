-- A request marks its session as used only if nobody holds the row. A decision or a block holds it (FOR SHARE)
-- until it commits; a repeat of that request must answer "in progress" instead of waiting for it, and whoever
-- holds the row has marked the session as used already. Same signature and grants, so an older copy of the
-- service runs beside this.
SET ROLE tg_owner;
SET search_path = tg;

CREATE OR REPLACE FUNCTION operator_session(p_token bytea, p_touch boolean)
RETURNS TABLE (tenant_id text, operator_id text, display_name text, role text, tenant_user_ref text,
               auth_time timestamptz, last_seen_at timestamptz, ends_at timestamptz, at timestamptz)
LANGUAGE plpgsql SECURITY DEFINER SET search_path = tg, pg_temp AS $$
#variable_conflict use_column
DECLARE
  t timestamptz := clock();
BEGIN
  IF p_touch THEN
    UPDATE operator_sessions s SET last_seen_at = t WHERE s.token_hmac IN (
      SELECT x.token_hmac FROM operator_sessions x WHERE x.token_hmac = p_token AND x.revoked_at IS NULL
        AND x.ends_at > t AND x.last_seen_at > t - interval '15 minutes' FOR NO KEY UPDATE SKIP LOCKED);
  END IF;
  RETURN QUERY SELECT o.tenant_id, o.operator_id, o.display_name, o.role, o.tenant_user_ref, s.auth_time,
      s.last_seen_at, s.ends_at, t
    FROM operator_sessions s JOIN operators o USING (tenant_id, operator_id) JOIN tenants n USING (tenant_id)
   WHERE s.token_hmac = p_token AND s.revoked_at IS NULL AND s.ends_at > t
     AND s.last_seen_at > t - interval '15 minutes' AND o.disabled_at IS NULL AND n.disabled_at IS NULL;
END $$;

RESET ROLE;
RESET search_path;
-- the service reads this at start and refuses an older schema
GRANT SELECT ON public.tg_schema_migrations TO PUBLIC;
