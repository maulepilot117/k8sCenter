LOCK TABLE ai_threads, ai_knowledge, ai_knowledge_content, ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_knowledge)
        OR EXISTS (SELECT FROM ai_audit_events WHERE action IN ('knowledge.read','knowledge.write')) THEN
        RAISE EXCEPTION 'Cannot discard saved AI knowledge or knowledge audit history';
    END IF;
END $$;
DROP TRIGGER ai_forget_thread ON ai_threads;
DROP FUNCTION ai_forget_thread_knowledge();
DROP TABLE ai_knowledge_content, ai_knowledge;

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import',
 'monitor.write','monitor.read','monitor.trigger','monitor.approve','operations.pause','operations.resume'));
