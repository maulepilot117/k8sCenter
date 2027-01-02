-- The state sent to the browser is never stored in plaintext. The sealed
-- flow includes the state itself so it cannot be moved to another digest.
CREATE TABLE access_oidc_flows (
    fingerprint bytea PRIMARY KEY CHECK (octet_length(fingerprint) = 32),
    encrypted_flow bytea NOT NULL,
    expires_at timestamptz NOT NULL
);
CREATE INDEX access_oidc_expiry ON access_oidc_flows(expires_at);
