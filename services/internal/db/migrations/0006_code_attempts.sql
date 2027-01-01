-- One row per call to a provider. A send is one row in code_sends, one operation and one reservation; each
-- provider it is handed to is claimed here before the call, and no provider twice.
SET ROLE tg_owner;
SET search_path = tg;

CREATE TABLE code_attempts (
  tenant_id    text NOT NULL,
  operation_id uuid NOT NULL,
  attempt      int  NOT NULL CHECK (attempt >= 1),
  adapter_id   text NOT NULL,
  claimed_at   timestamptz NOT NULL DEFAULT clock(),
  outcome      text CHECK (outcome IN ('accepted','rejected','not_sent','ambiguous')),
  settled_at   timestamptz,
  PRIMARY KEY (tenant_id, operation_id, attempt),
  UNIQUE (tenant_id, operation_id, adapter_id),
  FOREIGN KEY (tenant_id, operation_id) REFERENCES code_sends ON DELETE CASCADE
);
ALTER TABLE code_attempts ENABLE ROW LEVEL SECURITY;
CREATE POLICY tenant_only ON code_attempts TO tg_app
  USING (tenant_id = tg.current_tenant()) WITH CHECK (tenant_id = tg.current_tenant());
GRANT SELECT, INSERT, UPDATE ON code_attempts TO tg_worker;

RESET ROLE;
RESET search_path;
