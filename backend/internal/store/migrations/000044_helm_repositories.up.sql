-- Admin-managed Helm chart repositories (HTTP index or OCI registry) and the
-- two new link source kinds ('oci', 'repository') plus the 'installed' link
-- method. Migration 000044. Re-runnable (IF NOT EXISTS, DROP CONSTRAINT IF EXISTS).

CREATE TABLE IF NOT EXISTS helm_repositories (
    id           BIGSERIAL   PRIMARY KEY,
    name         TEXT        NOT NULL UNIQUE,
    kind         TEXT        NOT NULL CHECK (kind IN ('http', 'oci')),
    url          TEXT        NOT NULL,
    username     TEXT        NOT NULL DEFAULT '',
    password_enc BYTEA,
    created_by   TEXT        NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE helm_source_links DROP CONSTRAINT IF EXISTS helm_source_links_kind_check;
ALTER TABLE helm_source_links ADD CONSTRAINT helm_source_links_kind_check
    CHECK (kind IN ('artifacthub', 'repo', 'oci', 'repository'));
ALTER TABLE helm_source_links DROP CONSTRAINT IF EXISTS helm_source_links_method_check;
ALTER TABLE helm_source_links ADD CONSTRAINT helm_source_links_method_check
    CHECK (method IN ('matched', 'manual', 'installed'));
