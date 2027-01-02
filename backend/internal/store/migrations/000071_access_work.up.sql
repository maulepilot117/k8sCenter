ALTER TABLE access_state ADD COLUMN pilot_enabled boolean NOT NULL DEFAULT false;
ALTER TABLE access_targets DROP CONSTRAINT access_targets_mode_check,
    ADD CHECK (mode IN ('shadow','managed'));

-- One request credential per generation, never accessible via legacy clusters.auth_data.
-- No cascade from clusters: retain ownership evidence after target retirement.
CREATE TABLE access_enrollments (
    target_id text NOT NULL,
    generation text NOT NULL,
    origin text NOT NULL,
    catalog_digest text NOT NULL,
    guard_digest text NOT NULL,
    request_username text NOT NULL,
    request_uid text NOT NULL CHECK(request_uid <> ''),
    encrypted_token bytea NOT NULL,
    credential_revision bigint NOT NULL DEFAULT 1,
    expires_at timestamptz NOT NULL,
    renew_at timestamptz NOT NULL CHECK(renew_at < expires_at),
    PRIMARY KEY (target_id,generation),
    FOREIGN KEY (target_id,generation) REFERENCES access_targets
);
ALTER TABLE access_work DROP CONSTRAINT access_work_state_check,
    ADD CHECK (state IN ('shadow','offered','observed','blocked')),
    ADD COLUMN digest text NOT NULL DEFAULT '',
    ADD COLUMN lease_id uuid,
    ADD COLUMN lease_owner text,
    ADD COLUMN lease_until timestamptz,
    ADD COLUMN observed_at timestamptz,
    ADD COLUMN observed_by text,
    ADD COLUMN failure text NOT NULL DEFAULT '',
    ADD COLUMN retry_at timestamptz;
CREATE INDEX access_work_retry ON access_work(retry_at) WHERE state='blocked';
