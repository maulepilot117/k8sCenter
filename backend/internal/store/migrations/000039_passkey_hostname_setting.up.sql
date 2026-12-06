-- The passkey hostname an admin saved in Settings. Migration 000039.
-- Re-runnable (IF NOT EXISTS, COMMENT ON).
--
-- Browsers bind every passkey to a hostname, so passkeys work once the
-- server knows the hostname it is served on. A deployment can preset it
-- (auth.passkeys.rpid); without a preset, an admin confirms it under
-- Settings > Authentication and it is stored here. Empty means no admin has
-- saved one yet.
--
-- Purely additive: the singleton row takes the defaults.

ALTER TABLE app_settings
    ADD COLUMN IF NOT EXISTS passkeys_rp_id TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS passkeys_origins TEXT[] NOT NULL DEFAULT '{}';

COMMENT ON COLUMN app_settings.passkeys_rp_id IS
    'Hostname passkeys are bound to, saved by an admin. Ignored while the deployment sets auth.passkeys.rpid. See NOTES.txt (000039).';
COMMENT ON COLUMN app_settings.passkeys_origins IS
    'Browser origins passkey ceremonies may come from, saved with passkeys_rp_id. See NOTES.txt (000039).';
