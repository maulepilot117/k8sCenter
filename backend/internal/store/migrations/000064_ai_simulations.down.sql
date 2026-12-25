LOCK TABLE ai_simulations, ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_simulations)
        OR EXISTS (SELECT FROM ai_audit_events WHERE action='remediation.simulate') THEN
        RAISE EXCEPTION 'Cannot discard simulation evidence or audit history';
    END IF;
END $$;
DROP TABLE ai_simulations;

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import',
 'monitor.write','monitor.read','monitor.trigger','monitor.approve','operations.pause','operations.resume','knowledge.read','knowledge.write',
 'mcp.review','mcp.read','mcp.disable','mcp.credential','mcp.preview','mcp.invoke','mcp.quarantine',
 'workflow.read','workflow.publish','workflow.test','workflow.disable','workflow.start','workflow.control','workflow.preview','workflow.invoke'));
