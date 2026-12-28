-- Key sets revoked, kept apart from the key files so that restoring only one of the two keeps a revocation; and
-- which master secret this database belongs to, so that a lost key file is never silently replaced.
SET ROLE tg_owner;
SET search_path = tg;

CREATE TABLE revoked_key_sets (
  key_set    text PRIMARY KEY,
  revoked_at timestamptz NOT NULL DEFAULT clock()
);
CREATE TABLE installation (
  one         boolean PRIMARY KEY DEFAULT true CHECK (one),
  fingerprint bytea NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT clock()
);
GRANT SELECT ON revoked_key_sets TO tg_app;
GRANT SELECT, INSERT ON revoked_key_sets, installation TO tg_admin;

RESET ROLE;
RESET search_path;
