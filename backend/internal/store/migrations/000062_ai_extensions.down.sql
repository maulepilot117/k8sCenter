LOCK TABLE ai_mcp_tools, ai_mcp_credential_edits, ai_mcp_credentials, ai_mcp_previews, ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_mcp_tools)
        OR EXISTS (SELECT FROM ai_mcp_credentials)
        OR EXISTS (SELECT FROM ai_mcp_previews)
        OR EXISTS (SELECT FROM ai_audit_events WHERE action LIKE 'mcp.%') THEN
        RAISE EXCEPTION 'Cannot discard reviewed tools, MCP credentials, previews or audit history';
    END IF;
END $$;
DROP TABLE ai_mcp_previews, ai_mcp_credentials, ai_mcp_credential_edits, ai_mcp_tools;

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import',
 'monitor.write','monitor.read','monitor.trigger','monitor.approve','operations.pause','operations.resume','knowledge.read','knowledge.write'));
