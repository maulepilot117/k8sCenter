LOCK TABLE ai_monitor_runs, ai_monitor_events, ai_monitors, ai_consents, ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_monitors)
        OR EXISTS (SELECT FROM ai_consents WHERE purpose='monitor')
        OR EXISTS (SELECT FROM ai_audit_events WHERE action LIKE 'monitor.%') THEN
        RAISE EXCEPTION 'Cannot discard AI monitor definitions, runs, consent or audit history';
    END IF;
END $$;
DROP TABLE ai_monitor_runs, ai_monitor_events, ai_monitors;
DROP INDEX ai_monitor_consent;
ALTER TABLE ai_consents DROP CONSTRAINT ai_consents_purpose_check,
    ADD CONSTRAINT ai_consents_purpose_check CHECK (purpose IN ('investigation','probe'));

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import'));
