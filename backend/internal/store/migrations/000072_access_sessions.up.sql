CREATE TABLE access_sessions (
    family text PRIMARY KEY,
    principal_id uuid NOT NULL REFERENCES access_principals,
    user_id text NOT NULL,
    provider text NOT NULL,
    epoch bigint NOT NULL DEFAULT 0,
    cached_user jsonb,
    verified_at timestamptz,
    expires_at timestamptz NOT NULL DEFAULT (now() + interval '30 seconds'),
    revoked_at timestamptz
);
CREATE INDEX access_sessions_principal ON access_sessions(principal_id);
CREATE INDEX access_sessions_expiry ON access_sessions(expires_at);
-- Keep spent hashes linked to the family until cleanup. A concurrent logout
-- can still retire the successor after the refresh CAS wins.
CREATE TABLE access_refresh (
    fingerprint bytea PRIMARY KEY,
    family text NOT NULL REFERENCES access_sessions ON DELETE CASCADE,
    spent boolean NOT NULL DEFAULT false
);
CREATE UNIQUE INDEX access_refresh_current ON access_refresh(family) WHERE NOT spent;
CREATE INDEX access_refresh_history ON access_refresh(family);
CREATE FUNCTION access_end_suspended_sessions() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE access_sessions SET revoked_at=clock_timestamp()
      WHERE principal_id=NEW.id AND revoked_at IS NULL;
    RETURN NEW;
END $$;
CREATE TRIGGER access_suspend AFTER UPDATE OF suspended ON access_principals
    FOR EACH ROW WHEN (NEW.suspended AND NOT OLD.suspended)
    EXECUTE FUNCTION access_end_suspended_sessions();
