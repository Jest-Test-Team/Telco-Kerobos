-- The simulated message adapter's login: it adds a message to the mock inbox of the tenant it names, and can
-- read nothing. Mock deployments only.
DO $$
BEGIN
  CREATE ROLE tg_mock_delivery NOLOGIN;
EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;
END $$;

SET ROLE tg_owner;

GRANT USAGE ON SCHEMA mock, tg TO tg_mock_delivery;
GRANT INSERT ON mock.demo_messages TO tg_mock_delivery;
CREATE POLICY delivery_adds ON mock.demo_messages FOR INSERT TO tg_mock_delivery
  WITH CHECK (tenant_id = tg.current_tenant());

RESET ROLE;

-- Which version the schema is at was readable by every login; only the service's own roles need it.
REVOKE SELECT ON public.tg_schema_migrations FROM PUBLIC;
GRANT SELECT ON public.tg_schema_migrations TO tg_app, tg_worker, tg_archiver;

-- Two helpers were open to every login. request_role is called by triggers as whoever writes, review_gaps by the
-- decision; the delivery login is neither.
REVOKE ALL ON FUNCTION tg.request_role(), tg.review_gaps(jsonb) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION tg.request_role() TO tg_app, tg_worker, tg_admin;
GRANT EXECUTE ON FUNCTION tg.review_gaps(jsonb) TO tg_app;
