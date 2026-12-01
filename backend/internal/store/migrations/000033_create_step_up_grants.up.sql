-- Step-up grants (passkey plan U2, KTD5). Migration 000033. One row is an
-- open step-up window for one sign-in session, keyed by the session id the
-- access token carries as its "sid" claim. The guard reads it on every
-- guarded request; ending elevation, logout and user delete remove it, and a
-- background purge deletes expired rows. New table, no backfill.
-- Re-runnable (IF NOT EXISTS, COMMENT ON).

CREATE TABLE IF NOT EXISTS step_up_grants (
    session_id TEXT PRIMARY KEY
        CHECK (session_id <> '' AND length(session_id) <= 512),
    subject    TEXT NOT NULL
        CHECK (subject <> '' AND length(subject) <= 512),
    method     TEXT NOT NULL
        CHECK (method IN ('passkey', 'password', 'oidc')),
    granted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS step_up_grants_subject_idx ON step_up_grants (subject);
CREATE INDEX IF NOT EXISTS step_up_grants_expires_at_idx ON step_up_grants (expires_at);

COMMENT ON TABLE step_up_grants IS
    'Open step-up (re-verification) windows, one per sign-in session. An expired row is treated as absent and purged. (000033)';
COMMENT ON COLUMN step_up_grants.subject IS
    'The user id (JWT sub) the session belongs to. A grant is honoured only when the caller''s session id and subject both match. (000033)';
