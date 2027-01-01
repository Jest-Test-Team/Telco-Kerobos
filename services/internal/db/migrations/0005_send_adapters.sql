-- The adapters that may carry a tenant's codes. Empty: every configured one, as before.
SET ROLE tg_owner;
ALTER TABLE tg.tenants ADD COLUMN send_adapters text[] NOT NULL DEFAULT '{}';
RESET ROLE;
