-- Reverses 000038: drops the require-passkeys policy, so password users sign
-- in normally again. A server from before this migration does not know the
-- enroll-only scope and treats such a session as an ordinary one; its user
-- did sign in with a correct password. See NOTES.txt (000038).

ALTER TABLE app_settings DROP COLUMN IF EXISTS require_passkeys;
