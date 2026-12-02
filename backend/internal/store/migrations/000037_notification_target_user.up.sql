-- Per-user security alerts (passkey plan U11, KTD12). Migration 000037.
-- Re-runnable (IF NOT EXISTS, DROP CONSTRAINT IF EXISTS, COMMENT ON).
--
-- A 'security' notification tells one local user that their account changed:
-- a passkey added or removed, an enrollment link used, a password turned
-- off. target_user_id names that user, and the feed shows the row to no one
-- else, admins included. Such rows are never sent to an external channel.
-- Deleting the user deletes their alerts (ON DELETE CASCADE), and with them
-- their nc_reads rows.
--
-- Purely additive: existing rows keep a NULL target and pass both CHECKs.

ALTER TABLE nc_notifications
    ADD COLUMN IF NOT EXISTS target_user_id TEXT REFERENCES local_users(id) ON DELETE CASCADE;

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

-- A security row always names its one reader, and no other row names one,
-- so a row cannot be both broadcast by source and private by target.
ALTER TABLE nc_notifications DROP CONSTRAINT IF EXISTS nc_notifications_target_check;
ALTER TABLE nc_notifications ADD CONSTRAINT nc_notifications_target_check
    CHECK ((source = 'security') = (target_user_id IS NOT NULL));

-- Serves the feed's per-user predicate and the cascade on user delete.
CREATE INDEX IF NOT EXISTS idx_nc_notif_target
    ON nc_notifications (target_user_id, created_at DESC)
    WHERE target_user_id IS NOT NULL;

COMMENT ON COLUMN nc_notifications.target_user_id IS
    'The one local user a security notification is for (passkey plan KTD12). Set exactly when source = security. The feed, unread count and mark-read admit such a row only for this user; external dispatch and email digests skip it. See NOTES.txt (000037).';
