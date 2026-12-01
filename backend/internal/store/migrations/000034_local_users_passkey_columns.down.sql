-- Reverses 000034. Run 000035's down file first (the migrator does).
--
-- A passkey-only account has a NULL password_phc, which the old NOT NULL
-- constraint refuses. Each such row gets a locked sentinel that is not a PHC
-- string, so LocalProvider.Authenticate can never verify it: the account
-- cannot sign in until an admin resets its password (or the recovery
-- command issues one). Its passkeys are already gone with 000035's tables.

UPDATE local_users
   SET password_phc = '!locked:passkey-only-account-rolled-back'
 WHERE password_phc IS NULL;

ALTER TABLE local_users ALTER COLUMN password_phc SET NOT NULL;

ALTER TABLE local_users DROP CONSTRAINT IF EXISTS local_users_webauthn_user_handle_key;
ALTER TABLE local_users DROP CONSTRAINT IF EXISTS local_users_webauthn_user_handle_check;
ALTER TABLE local_users DROP CONSTRAINT IF EXISTS local_users_session_epoch_check;
ALTER TABLE local_users DROP COLUMN IF EXISTS webauthn_user_handle;
ALTER TABLE local_users DROP COLUMN IF EXISTS session_epoch;
