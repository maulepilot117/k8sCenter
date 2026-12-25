-- A trial is evidence only. Its ID is the audit operation ID. Target, rule,
-- registration and predicates stay encrypted even after a monitor is edited.
CREATE TABLE ai_simulations (
    id uuid PRIMARY KEY,
    owner_id text NOT NULL CHECK (owner_id <> ''),
    revision bigint NOT NULL CHECK (revision > 0),
    ciphertext bytea NOT NULL CHECK (octet_length(ciphertext) BETWEEN 1 AND 32768),
    key_version integer NOT NULL CHECK (key_version > 0),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX ai_simulations_expiry ON ai_simulations(created_at,id);
CREATE INDEX ai_simulations_rotation ON ai_simulations(key_version,id);
CREATE TRIGGER ai_charge AFTER INSERT OR UPDATE OF ciphertext,key_version OR DELETE ON ai_simulations
    FOR EACH ROW EXECUTE FUNCTION ai_charge_content();

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import',
 'monitor.write','monitor.read','monitor.trigger','monitor.approve','operations.pause','operations.resume','knowledge.read','knowledge.write',
 'mcp.review','mcp.read','mcp.disable','mcp.credential','mcp.preview','mcp.invoke','mcp.quarantine',
 'workflow.read','workflow.publish','workflow.test','workflow.disable','workflow.start','workflow.control','workflow.preview','workflow.invoke',
 'remediation.simulate'));
