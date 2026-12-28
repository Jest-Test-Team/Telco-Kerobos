-- What a provider later reported about one call, kept on the attempt. Reports are deduplicated in callback_events,
-- which the sweeper's role may now write and purge.
SET ROLE tg_owner;
ALTER TABLE tg.code_attempts ADD COLUMN delivery text CHECK (delivery IN ('accepted','rejected'));
GRANT INSERT ON tg.callback_events TO tg_worker;
RESET ROLE;
