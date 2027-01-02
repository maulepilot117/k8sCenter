ALTER TABLE clusters
  ADD COLUMN credential_revision BIGINT NOT NULL DEFAULT 1 CHECK (credential_revision > 0),
  ADD COLUMN credential_marker TEXT NOT NULL DEFAULT '',
  ADD COLUMN request_username TEXT NOT NULL DEFAULT '',
  ADD COLUMN request_uid TEXT NOT NULL DEFAULT '';

-- Never put an unverified target in the router's registry. Keep consumed
-- reservations as tombstones for retries, even after the cluster is removed.
CREATE TABLE pending_cluster_targets (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  display_name TEXT NOT NULL,
  api_server_url TEXT NOT NULL,
  ca_data BYTEA NOT NULL,
  actor_id TEXT NOT NULL,
  request_key TEXT NOT NULL,
  request_digest BYTEA NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at TIMESTAMPTZ NOT NULL DEFAULT now() + interval '15 minutes',
  status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','cancelled','expired','promoted')),
  UNIQUE (actor_id, request_key)
);
CREATE UNIQUE INDEX pending_cluster_name ON pending_cluster_targets(name) WHERE status='pending';
