LOCK TABLE ai_pause, ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM ai_pause WHERE singleton AND NOT paused)
        OR EXISTS (SELECT FROM ai_audit_events WHERE action IN ('operations.pause','operations.resume')) THEN
        RAISE EXCEPTION 'Cannot discard active AI pause or pause history';
    END IF;
END $$;
DROP TABLE ai_pause;

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import',
 'monitor.write','monitor.read','monitor.trigger','monitor.approve'));
