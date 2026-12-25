-- Keep searchable fields separate from encrypted grant snapshots. Both
-- envelopes share the existing byte quota, including rotation headroom.
CREATE TABLE ai_knowledge (
    id uuid PRIMARY KEY,
    owner_id text NOT NULL,
    cluster_id text NOT NULL,
    binding_id uuid NOT NULL REFERENCES clusters(ai_binding_id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    expires_at timestamptz NOT NULL,
    deleted_at timestamptz,
    audience_users text[] NOT NULL,
    audience_groups text[] NOT NULL,
    source_ids text[] NOT NULL,
    ciphertext bytea NOT NULL,
    key_version integer NOT NULL CHECK (key_version > 0)
);
CREATE TABLE ai_knowledge_content (
    id uuid PRIMARY KEY REFERENCES ai_knowledge(id) ON DELETE CASCADE,
    ciphertext bytea NOT NULL,
    key_version integer NOT NULL CHECK (key_version > 0)
);
CREATE TRIGGER ai_charge AFTER INSERT OR UPDATE OF ciphertext,key_version OR DELETE ON ai_knowledge
    FOR EACH ROW EXECUTE FUNCTION ai_charge_content();
CREATE TRIGGER ai_charge AFTER INSERT OR UPDATE OF ciphertext,key_version OR DELETE ON ai_knowledge_content
    FOR EACH ROW EXECUTE FUNCTION ai_charge_content();

CREATE INDEX ai_knowledge_binding ON ai_knowledge(binding_id);
CREATE INDEX ai_knowledge_candidates ON ai_knowledge(cluster_id,expires_at DESC,id) WHERE deleted_at IS NULL;
CREATE INDEX ai_knowledge_owned ON ai_knowledge(cluster_id,owner_id,id) WHERE deleted_at IS NULL;
CREATE INDEX ai_knowledge_provenance ON ai_knowledge USING gin(source_ids) WHERE deleted_at IS NULL;
CREATE INDEX ai_knowledge_cleanup ON ai_knowledge(coalesce(deleted_at,expires_at));
CREATE INDEX ai_knowledge_rotation ON ai_knowledge(key_version,id) WHERE deleted_at IS NULL;

-- DeleteThread removes live threads. PurgeThreads only removes rows
-- already expired at statement start. Saved snapshots outlive the latter.
CREATE FUNCTION ai_forget_thread_knowledge() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE ai_knowledge SET deleted_at=clock_timestamp()
        WHERE deleted_at IS NULL AND source_ids @> ARRAY[OLD.id::text];
    RETURN OLD;
END $$;
CREATE TRIGGER ai_forget_thread BEFORE DELETE ON ai_threads
    FOR EACH ROW WHEN (OLD.expires_at > statement_timestamp())
    EXECUTE FUNCTION ai_forget_thread_knowledge();

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import',
 'monitor.write','monitor.read','monitor.trigger','monitor.approve','operations.pause','operations.resume','knowledge.read','knowledge.write'));
