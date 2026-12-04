-- Reverses 000037: deletes every security notification, then drops the
-- target column and restores the 000031 source list. Security alerts are
-- lost; they are short-lived in-app notices, and the audit log keeps the
-- events they described. See NOTES.txt (000037).
--
-- The rows go first because restoring the narrower CHECK validates them.
-- Their nc_reads rows go with them (ON DELETE CASCADE). No rule can name
-- the source: rule validation refuses it (notifications.Source.Dispatchable).

DELETE FROM nc_notifications WHERE source = 'security';

ALTER TABLE nc_notifications DROP CONSTRAINT IF EXISTS nc_notifications_target_check;
DROP INDEX IF EXISTS idx_nc_notif_target;
ALTER TABLE nc_notifications DROP COLUMN IF EXISTS target_user_id;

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
        'rubrik'
    ));
