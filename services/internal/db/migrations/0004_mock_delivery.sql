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
