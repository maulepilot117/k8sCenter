-- Reverses 000035. Dropping these tables deletes every registered passkey,
-- in-flight ceremony and enrollment link: passkey-only accounts can no
-- longer sign in, and 000034's down file then locks them (NOTES.txt).
DROP TABLE IF EXISTS enrollment_links;
DROP TABLE IF EXISTS webauthn_ceremonies;
DROP TABLE IF EXISTS webauthn_credentials;
