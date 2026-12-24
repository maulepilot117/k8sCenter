LOCK TABLE ai_agent_runs,ai_agent_tests,ai_agents,ai_agent_revisions,ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_agent_runs) OR EXISTS (SELECT FROM ai_agent_tests)
        OR EXISTS (SELECT FROM ai_agent_revisions WHERE operation_id IS NOT NULL)
        OR EXISTS (SELECT FROM ai_audit_events WHERE action LIKE 'agent.%') THEN
        RAISE EXCEPTION 'Cannot discard AI agent history';
    END IF;
END $$;
DROP INDEX ai_consents_run_bytes;
DROP TABLE ai_agent_runs,ai_agent_tests,ai_agent_revisions,ai_agents;
DROP FUNCTION ai_guard_agent_revision();
ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke',
 'consent.approve','probe.approve','investigation.stop'));
