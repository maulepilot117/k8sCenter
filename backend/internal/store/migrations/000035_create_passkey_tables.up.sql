-- Passkey tables (passkey plan U8, KTD3, KTD11, KTD20, KTD22). Migration
-- 000035. New tables, no backfill. Re-runnable (IF NOT EXISTS, COMMENT ON).
--
-- Every row belongs to a local user and goes with it (ON DELETE CASCADE).
-- Lock order for every state change (KTD20): the local_users row FOR UPDATE
-- first, then enrollment_links, then webauthn_credentials. Expiry is always
-- compared against database now(), and a background loop purges expired
-- ceremonies and links used, superseded or expired more than 30 days ago.

-- One registered passkey. id addresses it in the API; credential_id is the
-- authenticator's own id, which sign-in looks it up by.
CREATE TABLE IF NOT EXISTS webauthn_credentials (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id            TEXT NOT NULL REFERENCES local_users (id) ON DELETE CASCADE,
    credential_id      BYTEA NOT NULL UNIQUE
        CHECK (octet_length(credential_id) BETWEEN 16 AND 1023),
    public_key         BYTEA NOT NULL CHECK (octet_length(public_key) > 0),
    rp_id              TEXT NOT NULL CHECK (rp_id <> '' AND length(rp_id) <= 253),
    attestation_format TEXT NOT NULL DEFAULT 'none' CHECK (length(attestation_format) <= 64),
    aaguid             BYTEA NOT NULL CHECK (octet_length(aaguid) = 16),
    sign_count         BIGINT NOT NULL DEFAULT 0 CHECK (sign_count BETWEEN 0 AND 4294967295),
    backup_eligible    BOOLEAN NOT NULL,
    backup_state       BOOLEAN NOT NULL,
    user_verified      BOOLEAN NOT NULL,
    transports         TEXT[] NOT NULL DEFAULT ARRAY[]::TEXT[]
        CHECK (cardinality(transports) <= 16),
    name               TEXT NOT NULL CHECK (btrim(name) <> '' AND length(name) <= 64),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at       TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS webauthn_credentials_user_id_idx ON webauthn_credentials (user_id);

-- One in-flight ceremony: the go-webauthn session data (challenge and
-- options), valid 5 minutes and deleted when finished, so it can be finished
-- once. kind binds it to the endpoint that may finish it. user_id is NULL for
-- a discoverable sign-in and for a first-admin setup registration;
-- session_id binds a step-up ceremony to the sign-in session that began it;
-- link_token_hash binds an enrollment-link registration to its link.
CREATE TABLE IF NOT EXISTS webauthn_ceremonies (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    kind            TEXT NOT NULL CHECK (kind IN ('register', 'login', 'step_up')),
    user_id         TEXT REFERENCES local_users (id) ON DELETE CASCADE,
    session_id      TEXT CHECK (session_id IS NULL OR (session_id <> '' AND length(session_id) <= 512)),
    link_token_hash BYTEA CHECK (link_token_hash IS NULL OR octet_length(link_token_hash) = 32),
    session_data    JSONB NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at      TIMESTAMPTZ NOT NULL,
    CHECK (kind <> 'login' OR user_id IS NULL),
    CHECK (kind <> 'step_up' OR (user_id IS NOT NULL AND session_id IS NOT NULL)),
    CHECK (link_token_hash IS NULL OR kind = 'register')
);

CREATE INDEX IF NOT EXISTS webauthn_ceremonies_user_id_idx ON webauthn_ceremonies (user_id);
CREATE INDEX IF NOT EXISTS webauthn_ceremonies_expires_at_idx ON webauthn_ceremonies (expires_at);

-- One enrollment link. Only the SHA-256 of the 256-bit token is stored; the
-- token itself rides in the URL fragment (KTD11). A link is active while it
-- is neither used nor superseded nor expired, and an account has at most one
-- unused, unsuperseded link: issuing a new one supersedes the old one in the
-- same transaction.
CREATE TABLE IF NOT EXISTS enrollment_links (
    token_hash    BYTEA PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    user_id       TEXT NOT NULL REFERENCES local_users (id) ON DELETE CASCADE,
    purpose       TEXT NOT NULL CHECK (purpose IN ('enroll', 'recovery')),
    issued_by     TEXT NOT NULL CHECK (issued_by <> '' AND length(issued_by) <= 512),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL,
    used_at       TIMESTAMPTZ,
    superseded_at TIMESTAMPTZ,
    CHECK (expires_at > created_at),
    CHECK (used_at IS NULL OR superseded_at IS NULL)
);

CREATE UNIQUE INDEX IF NOT EXISTS enrollment_links_one_open_per_user_idx
    ON enrollment_links (user_id)
    WHERE used_at IS NULL AND superseded_at IS NULL;
CREATE INDEX IF NOT EXISTS enrollment_links_expires_at_idx ON enrollment_links (expires_at);

COMMENT ON TABLE webauthn_credentials IS
    'Registered passkeys of local users. An account never holds both a password and passkeys, and its last passkey cannot be removed by its owner. (000035)';
COMMENT ON COLUMN webauthn_credentials.sign_count IS
    'Authenticator signature counter (uint32). Advisory for synced passkeys: a regression is audited, and rejected only when the credential is not backup-eligible. (000035)';
COMMENT ON COLUMN webauthn_credentials.aaguid IS
    'Authenticator model id, self-reported under none attestation; all zeros when unknown. Display only. (000035)';
COMMENT ON TABLE webauthn_ceremonies IS
    'In-flight WebAuthn ceremonies (5-minute TTL), deleted when finished so each can be finished once. Expired rows are treated as absent and purged. (000035)';
COMMENT ON TABLE enrollment_links IS
    'One-time passkey enrollment links. Stores only the SHA-256 of the token. Redemption marks used_at and inserts the credential in one transaction; the credential owner comes from this row, never the request. (000035)';
COMMENT ON COLUMN enrollment_links.issued_by IS
    'Subject of the admin who issued the link (any provider, so not a foreign key), or system:recovery for the recovery command. (000035)';
