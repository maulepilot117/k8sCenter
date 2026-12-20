-- Helm release tracking: snapshots of the releases seen, the upstream source a
-- release is linked to, and the last version check. Migration 000042.
-- Re-runnable (IF NOT EXISTS).
--
-- Keyed by (cluster_id, namespace, release). cluster_id '' is the local
-- cluster. A link and a check hang off their snapshot, so pruning a snapshot
-- removes both.

CREATE TABLE IF NOT EXISTS helm_release_snapshots (
    cluster_id    TEXT        NOT NULL DEFAULT '',
    namespace     TEXT        NOT NULL,
    release       TEXT        NOT NULL,
    chart         TEXT        NOT NULL DEFAULT '',
    chart_version TEXT        NOT NULL DEFAULT '',
    app_version   TEXT        NOT NULL DEFAULT '',
    icon          TEXT        NOT NULL DEFAULT '',
    match         JSONB       NOT NULL DEFAULT '{}',
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, namespace, release)
);

CREATE TABLE IF NOT EXISTS helm_source_links (
    cluster_id TEXT        NOT NULL,
    namespace  TEXT        NOT NULL,
    release    TEXT        NOT NULL,
    kind       TEXT        NOT NULL CHECK (kind IN ('artifacthub', 'repo')),
    ref        TEXT        NOT NULL,
    chart      TEXT        NOT NULL DEFAULT '',
    method     TEXT        NOT NULL CHECK (method IN ('matched', 'manual')),
    linked_by  TEXT        NOT NULL DEFAULT '',
    linked_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (cluster_id, namespace, release),
    FOREIGN KEY (cluster_id, namespace, release)
        REFERENCES helm_release_snapshots (cluster_id, namespace, release) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS helm_version_checks (
    cluster_id    TEXT        NOT NULL,
    namespace     TEXT        NOT NULL,
    release       TEXT        NOT NULL,
    status        TEXT        NOT NULL,
    latest        TEXT        NOT NULL DEFAULT '',
    checked_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    detail        TEXT        NOT NULL DEFAULT '',
    last_notified TEXT        NOT NULL DEFAULT '',
    candidates    JSONB       NOT NULL DEFAULT '[]',
    PRIMARY KEY (cluster_id, namespace, release),
    FOREIGN KEY (cluster_id, namespace, release)
        REFERENCES helm_release_snapshots (cluster_id, namespace, release) ON DELETE CASCADE
);
