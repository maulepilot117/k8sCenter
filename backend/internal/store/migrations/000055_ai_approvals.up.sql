ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import'));

-- The encrypted preview is erased on expiry. Preserve the registration pin
-- on the immutable approval for owner-scoped operation lookups. Never infer
-- a registration for pre-existing rows from the current cluster.
ALTER TABLE ai_approvals ADD COLUMN cluster_id TEXT, ADD COLUMN cluster_generation TEXT, ADD COLUMN binding_id UUID,
 ADD CONSTRAINT ai_approval_registration CHECK (
    binding_id IS NOT NULL AND
    cluster_id IS NOT NULL AND octet_length(cluster_id) BETWEEN 1 AND 1024 AND
    cluster_generation IS NOT NULL AND octet_length(cluster_generation) BETWEEN 1 AND 1024 AND
    operation_id::text ~ '^.{14}4...-[89ab]'
 ) NOT VALID;

-- Receipts expire independently. Each tracked apply uses the item operation ID.
ALTER TABLE ai_plan_items
 ADD COLUMN receipt_id UUID CHECK (receipt_id=operation_id),
 ADD COLUMN object_uid TEXT CHECK (octet_length(object_uid) BETWEEN 1 AND 1024);
