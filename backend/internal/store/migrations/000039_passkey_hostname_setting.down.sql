-- Reverses 000039: drops the admin-saved passkey hostname. On an install
-- without auth.passkeys.rpid, passkeys stop working until the hostname is
-- saved again (with the same value, so existing passkeys keep working).
-- See NOTES.txt (000039).

ALTER TABLE app_settings
    DROP COLUMN IF EXISTS passkeys_origins,
    DROP COLUMN IF EXISTS passkeys_rp_id;
