-- Managed hubs share one fixed window per authentication bucket.
-- Persist only a fingerprint of the scope and key, never an IP or username.
CREATE TABLE access_rates (
    fingerprint bytea PRIMARY KEY CHECK (octet_length(fingerprint) = 32),
    attempts integer NOT NULL CHECK (attempts > 0),
    expires_at timestamptz NOT NULL
);
CREATE INDEX access_rates_expiry ON access_rates(expires_at);
