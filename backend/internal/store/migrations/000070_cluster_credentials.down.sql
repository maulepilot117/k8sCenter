DO $$
BEGIN
  IF EXISTS (SELECT FROM pending_cluster_targets) OR EXISTS (SELECT FROM clusters WHERE credential_revision > 1 OR credential_marker <> '') THEN
    RAISE EXCEPTION 'cluster credential pins and pending target history must be preserved';
  END IF;
END $$;
DROP TABLE pending_cluster_targets;
ALTER TABLE clusters DROP COLUMN request_uid, DROP COLUMN request_username, DROP COLUMN credential_marker, DROP COLUMN credential_revision;
