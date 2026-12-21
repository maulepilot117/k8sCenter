-- Adds 'helm' to the notification source CHECK: the Helm version checker
-- emits an update alert per new chart version (source 'helm'). Migration
-- 000043. Re-runnable (DROP CONSTRAINT IF EXISTS). Purely additive.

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
        'security',
        'helm'
    ));
