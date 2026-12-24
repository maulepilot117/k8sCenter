-- Capacity is installation-wide. Replica count never changes these limits.
CREATE TABLE ai_pool_slots (
    pool TEXT PRIMARY KEY CHECK (pool IN ('shared','interactive','background')),
    capacity INTEGER NOT NULL CHECK (capacity BETWEEN 1 AND 256)
);
INSERT INTO ai_pool_slots (pool,capacity) VALUES ('shared',1);

CREATE TABLE ai_jobs (
    id UUID PRIMARY KEY,
    owner_id TEXT NOT NULL CHECK (owner_id <> ''),
    pool TEXT NOT NULL CHECK (pool IN ('interactive','background')),
    status TEXT NOT NULL CHECK (status IN
        ('queued','running','waiting','completed','failed','expired','uncertain','canceled')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    deadline TIMESTAMPTZ NOT NULL CHECK (isfinite(deadline)),
    dedup_hash BYTEA CHECK (pool='background' AND octet_length(dedup_hash)=32 OR dedup_hash IS NULL),
    ciphertext BYTEA NOT NULL CHECK (octet_length(ciphertext) BETWEEN 1 AND 131072),
    key_version INTEGER NOT NULL CHECK (key_version > 0),
    worker_id TEXT,
    epoch BIGINT NOT NULL DEFAULT 0 CHECK (epoch >= 0),
    lease_until TIMESTAMPTZ,
    retries INTEGER NOT NULL DEFAULT 0 CHECK (retries BETWEEN 0 AND 2),
    attempt_id UUID UNIQUE REFERENCES ai_reservations(attempt_id),
    operation_id UUID UNIQUE,
    sequence BIGINT NOT NULL DEFAULT 0 CHECK (sequence BETWEEN 0 AND 4096),
    event_bytes BIGINT NOT NULL DEFAULT 0 CHECK (event_bytes BETWEEN 0 AND 4194304),
    CHECK (attempt_id IS NULL OR operation_id IS NULL),
    CHECK ((status='running' AND worker_id IS NOT NULL AND worker_id <> '' AND epoch>0
             AND lease_until IS NOT NULL AND isfinite(lease_until)) OR
           (status<>'running' AND worker_id IS NULL AND lease_until IS NULL)),
    CHECK (status NOT IN ('queued','waiting') OR (attempt_id IS NULL AND operation_id IS NULL))
);
CREATE UNIQUE INDEX ai_jobs_dedup ON ai_jobs(dedup_hash)
    WHERE dedup_hash IS NOT NULL AND status IN ('queued','running','waiting');
CREATE INDEX ai_jobs_owner ON ai_jobs(owner_id,created_at);
CREATE INDEX ai_jobs_pending ON ai_jobs(pool,created_at,id) WHERE status IN ('queued','running');
CREATE INDEX ai_jobs_expiry ON ai_jobs(deadline) WHERE status IN ('queued','running','waiting');
CREATE INDEX ai_jobs_lease ON ai_jobs(lease_until) WHERE status='running';
CREATE INDEX ai_jobs_rotation ON ai_jobs(key_version,id);

-- A coalesced trigger needs its own durable idempotency key even after the
-- canonical job finishes. Store no extra copy of the input or scope.
CREATE TABLE ai_job_requests (
    request_id UUID PRIMARY KEY,
    job_id UUID NOT NULL REFERENCES ai_jobs(id) ON DELETE CASCADE,
    fingerprint BYTEA NOT NULL CHECK (octet_length(fingerprint)=32)
);
CREATE INDEX ai_job_requests_parent ON ai_job_requests(job_id);

CREATE TABLE ai_job_events (
    job_id UUID NOT NULL REFERENCES ai_jobs(id) ON DELETE CASCADE,
    sequence BIGINT NOT NULL CHECK (sequence BETWEEN 1 AND 4096),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    ciphertext BYTEA NOT NULL CHECK (octet_length(ciphertext) BETWEEN 1 AND 131072),
    key_version INTEGER NOT NULL CHECK (key_version > 0),
    PRIMARY KEY (job_id,sequence)
);
CREATE INDEX ai_job_events_rotation ON ai_job_events(key_version,job_id,sequence);
