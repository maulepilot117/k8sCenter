-- Passkey columns on local_users (passkey plan U8, KTD4, KTD6, KTD1).
-- Migration 000034. Re-runnable (IF NOT EXISTS, guarded DO blocks).
--
-- password_phc becomes nullable: a passkey-only account has no password.
-- The sign-in method is derived, never stored (KTD4).
--
-- session_epoch is bumped, in the same transaction as the change, by first
-- enrollment, passkey removal or revoke, link redemption on an existing
-- account and the recovery command. Tokens minted at a lower epoch stop
-- working (KTD6).
--
-- webauthn_user_handle is the random WebAuthn user handle (at most 64 bytes,
-- no personal data), set when the account registers its first passkey.
-- Discoverable passkey sign-in returns it, and it maps back to the account.
--
-- ROLLBACK HAZARD: once any row has a NULL password_phc, no pre-000034
-- binary may run against the database; it assumes every row has one. The
-- down file writes a locked sentinel into those rows first (NOTES.txt).

ALTER TABLE local_users ALTER COLUMN password_phc DROP NOT NULL;

ALTER TABLE local_users
    ADD COLUMN IF NOT EXISTS session_epoch BIGINT NOT NULL DEFAULT 0;

ALTER TABLE local_users
    ADD COLUMN IF NOT EXISTS webauthn_user_handle BYTEA;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                   WHERE conname = 'local_users_session_epoch_check'
                     AND conrelid = 'local_users'::regclass) THEN
        ALTER TABLE local_users
            ADD CONSTRAINT local_users_session_epoch_check CHECK (session_epoch >= 0);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                   WHERE conname = 'local_users_webauthn_user_handle_check'
                     AND conrelid = 'local_users'::regclass) THEN
        ALTER TABLE local_users
            ADD CONSTRAINT local_users_webauthn_user_handle_check
            CHECK (webauthn_user_handle IS NULL OR octet_length(webauthn_user_handle) BETWEEN 16 AND 64);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                   WHERE conname = 'local_users_webauthn_user_handle_key'
                     AND conrelid = 'local_users'::regclass) THEN
        ALTER TABLE local_users
            ADD CONSTRAINT local_users_webauthn_user_handle_key UNIQUE (webauthn_user_handle);
    END IF;
END
$$;

COMMENT ON COLUMN local_users.password_phc IS
    'Argon2id PHC string. NULL for a passkey-only account or one awaiting enrollment; an account never holds both a password and passkeys. (000034)';
COMMENT ON COLUMN local_users.session_epoch IS
    'Incremented when the account''s credentials change in a way that must end its other sessions. Tokens carry the epoch they were minted at. (000034)';
COMMENT ON COLUMN local_users.webauthn_user_handle IS
    'Random WebAuthn user handle (16-64 bytes), set at first passkey registration. Discoverable sign-in maps it back to the account. (000034)';
