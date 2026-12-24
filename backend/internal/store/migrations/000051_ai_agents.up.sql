ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke',
 'consent.approve','probe.approve','investigation.stop',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback'));

-- Drafts advance the head, never the published pointer. The epoch fences
-- pre-disable pins even when a later rollback restores identical content.
CREATE TABLE ai_agents (
    id TEXT PRIMARY KEY CHECK (octet_length(id) BETWEEN 1 AND 128),
    seq BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    owner_id TEXT NOT NULL CHECK (octet_length(owner_id) BETWEEN 1 AND 1024),
    head BIGINT NOT NULL CHECK (head>0),
    active BIGINT CHECK (active>0 AND active<=head),
    disable_epoch BIGINT NOT NULL DEFAULT 0 CHECK (disable_epoch>=0)
);
CREATE TABLE ai_agent_revisions (
    agent_id TEXT NOT NULL REFERENCES ai_agents(id),
    revision BIGINT NOT NULL CHECK (revision>0),
    state TEXT NOT NULL CHECK (state IN ('draft','published','disabled')),
    publisher_id TEXT NOT NULL CHECK (octet_length(publisher_id) BETWEEN 1 AND 1024),
    operation_id UUID,
    disable_epoch BIGINT NOT NULL CHECK (disable_epoch>=0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    ciphertext BYTEA,
    key_version INTEGER,
    PRIMARY KEY (agent_id,revision),
    UNIQUE (publisher_id,operation_id),
    CHECK ((agent_id IN ('general','sre') AND revision=1 AND publisher_id='system'
            AND state='published' AND disable_epoch=0 AND operation_id IS NULL
            AND ciphertext IS NULL AND key_version IS NULL) OR
           (operation_id IS NOT NULL AND ciphertext IS NOT NULL
            AND octet_length(ciphertext) BETWEEN 1 AND 262144
            AND key_version IS NOT NULL AND key_version>0))
);
CREATE INDEX ai_agents_rotation ON ai_agent_revisions(key_version,agent_id,revision);
ALTER TABLE ai_agents
    ADD FOREIGN KEY (id,head) REFERENCES ai_agent_revisions(agent_id,revision) DEFERRABLE INITIALLY DEFERRED,
    ADD FOREIGN KEY (id,active) REFERENCES ai_agent_revisions(agent_id,revision) DEFERRABLE INITIALLY DEFERRED;

-- Instructions for these two immutable templates ship with the binary.
WITH seeds AS (
    INSERT INTO ai_agents(id,owner_id,head,active)
    VALUES ('general','system',1,1),('sre','system',1,1) RETURNING id
)
INSERT INTO ai_agent_revisions(agent_id,revision,state,publisher_id,disable_epoch)
SELECT id,1,'published','system',0 FROM seeds;

CREATE FUNCTION ai_guard_agent_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='UPDATE' AND NEW.key_version>OLD.key_version AND
        (to_jsonb(NEW)-'ciphertext'-'key_version')=(to_jsonb(OLD)-'ciphertext'-'key_version') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'Agent revisions are immutable';
END $$;
CREATE TRIGGER ai_agent_revision_immutable BEFORE UPDATE OR DELETE ON ai_agent_revisions
    FOR EACH ROW EXECUTE FUNCTION ai_guard_agent_revision();
