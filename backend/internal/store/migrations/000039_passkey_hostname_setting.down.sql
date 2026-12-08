-- Reverses 000039: drops the admin-saved passkey hostname. See NOTES.txt
-- (000039).
--
-- Step 1: refuse while a hostname is saved. The release before 000039 reads
-- the hostname only from auth.passkeys.rpid; without it that release treats
-- passkeys as off, and resetting a password there removes the account's
-- passkeys (R15). Dropping the saved hostname silently would take passkey
-- sign-in away from every account. The operator scales the backend to zero
-- (each start re-applies migrations and copies a preset back into the row),
-- clears the row, and gives the older release auth.passkeys.rpid set to the
-- saved value, as the refusal says. Run
-- through the migrator, the refusal leaves schema_migrations at 38, DIRTY,
-- with the schema still at 39; NOTES.txt (000039) says how to reset it.

DO $$
DECLARE
    saved TEXT;
BEGIN
    -- Re-runnable: once the column is gone there is nothing to protect.
    IF NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = current_schema()
          AND table_name = 'app_settings'
          AND column_name = 'passkeys_rp_id'
    ) THEN
        RETURN;
    END IF;
    SELECT passkeys_rp_id INTO saved FROM app_settings WHERE id = 1;
    IF saved IS NOT NULL AND saved <> '' THEN
        RAISE EXCEPTION
            'Cannot apply 000039 down: the passkey hostname % is saved in app_settings, and the release before 000039 reads it only from auth.passkeys.rpid. Scale the backend to zero, clear it with UPDATE app_settings SET passkeys_rp_id = '''', passkeys_origins = ''{}'' WHERE id = 1, and set auth.passkeys.rpid (and auth.passkeys.origins) to it on the older release (steps: backend/internal/store/migrations/NOTES.txt, 000039).',
            saved;
    END IF;
END $$;

-- Step 2: drop the columns.

ALTER TABLE app_settings
    DROP COLUMN IF EXISTS passkeys_origins,
    DROP COLUMN IF EXISTS passkeys_rp_id;
