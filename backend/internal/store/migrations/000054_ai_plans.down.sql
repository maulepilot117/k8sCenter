LOCK TABLE ai_plans, ai_plan_items, ai_approvals, ai_audit_events,
    ai_agents, ai_agent_revisions, ai_agent_runs IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_plans)
        OR EXISTS (SELECT FROM ai_audit_events WHERE action='plan.preview')
        OR EXISTS (SELECT FROM ai_agent_runs WHERE agent_id='deployment')
        OR EXISTS (SELECT FROM ai_agent_revisions WHERE agent_id='deployment' AND revision<>1)
        OR NOT EXISTS (SELECT FROM ai_agents WHERE id='deployment' AND owner_id='system'
                       AND head=1 AND active=1 AND disable_epoch=0) THEN
        RAISE EXCEPTION 'Cannot discard AI plan or Deployment history';
    END IF;
END $$;
DROP TABLE ai_approvals, ai_plan_items, ai_plans;
DROP FUNCTION ai_guard_approval();
DROP FUNCTION ai_guard_plan();

-- Remove only the unchanged system seed while the tables are exclusively locked.
ALTER TABLE ai_agent_revisions DISABLE TRIGGER ai_agent_revision_immutable;
DELETE FROM ai_agent_revisions WHERE agent_id='deployment' AND revision=1;
DELETE FROM ai_agents WHERE id='deployment';
SET CONSTRAINTS ALL IMMEDIATE;
ALTER TABLE ai_agent_revisions ENABLE TRIGGER ai_agent_revision_immutable;

ALTER TABLE ai_agent_revisions DROP CONSTRAINT ai_agent_revisions_check,
 ADD CONSTRAINT ai_agent_revisions_check CHECK (
    (agent_id IN ('general','sre') AND revision=1 AND publisher_id='system'
     AND state='published' AND disable_epoch=0 AND operation_id IS NULL
     AND ciphertext IS NULL AND key_version IS NULL) OR
    (operation_id IS NOT NULL AND ciphertext IS NOT NULL
     AND octet_length(ciphertext) BETWEEN 1 AND 262144
     AND key_version IS NOT NULL AND key_version>0)
);

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import'));
