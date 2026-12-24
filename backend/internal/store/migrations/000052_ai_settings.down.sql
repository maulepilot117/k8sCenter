LOCK TABLE ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_audit_events WHERE action IN ('connection.test','budget.create')) THEN
        RAISE EXCEPTION 'Cannot discard AI settings audit history';
    END IF;
END $$;

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke',
 'consent.approve','probe.approve','investigation.stop',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import'));
