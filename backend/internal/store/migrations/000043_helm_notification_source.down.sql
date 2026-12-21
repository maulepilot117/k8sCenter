-- Reverses 000043: deletes every Helm update alert (short-lived notices; the
-- checker raises them again after a roll-forward only for versions newer
-- than the last one announced), strips 'helm' from rule source filters, and
-- restores the 000037 source list. A rule that targeted only helm is
-- disabled first: an empty filter matches every source.

DELETE FROM nc_notifications WHERE source = 'helm';

UPDATE nc_rules
SET enabled = false, updated_at = now(), updated_by = 'migration-000043-down'
WHERE enabled
  AND 'helm' = ANY(source_filter)
  AND NOT EXISTS (SELECT 1 FROM unnest(source_filter) AS s WHERE s <> 'helm');

UPDATE nc_rules
SET source_filter = ARRAY(SELECT s FROM unnest(source_filter) AS s WHERE s <> 'helm')
WHERE 'helm' = ANY(source_filter);

ALTER TABLE nc_notifications DROP CONSTRAINT IF EXISTS nc_notifications_source_check;
ALTER TABLE nc_notifications ADD CONSTRAINT nc_notifications_source_check
    CHECK (source IN (
        'alert',
        'policy',
        'gitops',
        'diagnostic',
        'scan',
        'cluster',
        'audit',
        'velero',
        'certmanager',
        'limits',
        'external_secrets',
        'rubrik',
        'security'
    ));
