-- The require-passkeys policy (passkey plan U15, KTD14). Migration 000038.
-- Re-runnable (IF NOT EXISTS, COMMENT ON).
--
-- While it is true, a local user who signs in with a password gets an
-- enroll-only session: they can register a passkey and nothing else, and
-- their password stops working once they do. Off by default. The server
-- refuses to turn it on while passkeys are unavailable.
--
-- Purely additive: the singleton row takes the default.

ALTER TABLE app_settings
    ADD COLUMN IF NOT EXISTS require_passkeys BOOLEAN NOT NULL DEFAULT false;

COMMENT ON COLUMN app_settings.require_passkeys IS
    'Require-passkeys policy (passkey plan KTD14). When true, a local password sign-in issues an enroll-only session until the user registers a passkey. See NOTES.txt (000038).';
