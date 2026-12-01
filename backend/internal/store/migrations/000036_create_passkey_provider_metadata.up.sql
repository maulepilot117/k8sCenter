-- Passkey provider names from FIDO C-MDS (passkey plan U9b, KTD15).
-- Migration 000036. New table, seeded with its one row. Re-runnable
-- (IF NOT EXISTS, ON CONFLICT DO NOTHING, COMMENT ON).
--
-- One row (id = 1) holds the last FIDO Convenience Metadata Service copy the
-- backend fetched, reduced to AAGUID -> English provider name. The whole map
-- is replaced in one UPDATE, so a reader never sees half of two copies.
-- next_attempt_at is a lease: a replica claims a refresh by moving it into
-- the future, so only one replica fetches at a time.
CREATE TABLE IF NOT EXISTS passkey_provider_metadata (
    id              SMALLINT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
    serial          BIGINT NOT NULL DEFAULT 0 CHECK (serial >= 0),
    names           JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(names) = 'object'),
    fetched_at      TIMESTAMPTZ,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT '-infinity',
    last_error      TEXT CHECK (last_error IS NULL OR length(last_error) <= 1024)
);

INSERT INTO passkey_provider_metadata (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

COMMENT ON TABLE passkey_provider_metadata IS
    'Cached FIDO C-MDS provider names (AAGUID -> en-US name); one row, refreshed at most daily.';
COMMENT ON COLUMN passkey_provider_metadata.serial IS
    'C-MDS serial (no) of the cached copy; 0 before the first successful fetch.';
COMMENT ON COLUMN passkey_provider_metadata.next_attempt_at IS
    'Earliest time any replica may fetch again; claiming a refresh moves it forward.';
