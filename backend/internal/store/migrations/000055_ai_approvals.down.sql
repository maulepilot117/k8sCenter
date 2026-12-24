LOCK TABLE ai_approvals, ai_plan_items, ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_approvals WHERE cluster_id IS NOT NULL)
        OR EXISTS (SELECT FROM ai_plan_items WHERE receipt_id IS NOT NULL OR object_uid IS NOT NULL)
        OR EXISTS (SELECT FROM ai_audit_events WHERE action IN ('plan.approve','plan.execute')) THEN
        RAISE EXCEPTION 'Cannot discard AI operation or audit history';
    END IF;
END $$;
ALTER TABLE ai_approvals DROP COLUMN cluster_id, DROP COLUMN cluster_generation, DROP COLUMN binding_id;
ALTER TABLE ai_plan_items DROP COLUMN receipt_id, DROP COLUMN object_uid;

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import'));
