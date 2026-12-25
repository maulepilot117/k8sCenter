ALTER TABLE ai_agent_revisions DROP CONSTRAINT ai_agent_revisions_check,
 ADD CONSTRAINT ai_agent_revisions_check CHECK (
    (agent_id IN ('general','sre','deployment') AND revision=1 AND publisher_id='system'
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
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import'));

WITH seed AS (
    INSERT INTO ai_agents(id,owner_id,head,active) VALUES ('deployment','system',1,1) RETURNING id
)
INSERT INTO ai_agent_revisions(agent_id,revision,state,publisher_id,disable_epoch)
SELECT id,1,'published','system',0 FROM seed;

-- One envelope authenticates the whole ordered request, pins, admission
-- responses and review. Expiry erases the envelope but keeps the operation
-- receipt so retrying an old request cannot create a new approval window.
CREATE TABLE ai_plans (
    id UUID PRIMARY KEY,
    operation_id UUID NOT NULL UNIQUE,
    owner_id TEXT NOT NULL CHECK (octet_length(owner_id) BETWEEN 1 AND 1024),
    revision BIGINT NOT NULL CHECK (revision>0),
    digest BYTEA NOT NULL CHECK (octet_length(digest)=32),
    created_at TIMESTAMPTZ NOT NULL CHECK (isfinite(created_at)),
    expires_at TIMESTAMPTZ NOT NULL CHECK (expires_at>created_at AND expires_at<=created_at+interval '5 minutes'),
    approval_eligible BOOLEAN NOT NULL,
    ciphertext BYTEA CHECK (octet_length(ciphertext) BETWEEN 1 AND 16777216),
    key_version INTEGER CHECK (key_version>0),
    CHECK ((ciphertext IS NULL)=(key_version IS NULL)),
    UNIQUE(id,revision,owner_id,digest,approval_eligible)
);
CREATE INDEX ai_plans_owner ON ai_plans(owner_id,created_at DESC);
CREATE INDEX ai_plans_expiry ON ai_plans(expires_at) WHERE ciphertext IS NOT NULL;
CREATE INDEX ai_plans_rotation ON ai_plans(key_version,id) WHERE ciphertext IS NOT NULL;

CREATE FUNCTION ai_guard_plan() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (NEW.id,NEW.operation_id,NEW.owner_id,NEW.revision,NEW.digest,NEW.created_at,NEW.expires_at,NEW.approval_eligible)
       IS DISTINCT FROM
       (OLD.id,OLD.operation_id,OLD.owner_id,OLD.revision,OLD.digest,OLD.created_at,OLD.expires_at,OLD.approval_eligible)
       OR OLD.ciphertext IS NULL OR NOT (
           (NEW.ciphertext IS NULL AND OLD.expires_at<=clock_timestamp())
           OR (NEW.ciphertext IS NOT NULL AND NEW.key_version>OLD.key_version)
       ) THEN
        RAISE EXCEPTION 'AI previews are immutable';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER ai_plan_immutable BEFORE UPDATE ON ai_plans
    FOR EACH ROW EXECUTE FUNCTION ai_guard_plan();

-- Execution updates results by the same one-based position as the snapshot.
CREATE TABLE ai_plan_items (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plan_id UUID NOT NULL REFERENCES ai_plans(id),
    position SMALLINT NOT NULL CHECK (position BETWEEN 1 AND 2),
    operation_id UUID NOT NULL UNIQUE CHECK (operation_id::text ~ '^.{14}4...-[89ab]'),
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','running','succeeded','failed','diverged','uncertain','skipped')),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision>0),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    UNIQUE(plan_id,position)
);
CREATE INDEX ai_plan_items_pending ON ai_plan_items(updated_at) WHERE status IN ('running','uncertain');

-- The initiating human alone can consume a given eligible revision once.
CREATE TABLE ai_approvals (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plan_id UUID NOT NULL,
    plan_revision BIGINT NOT NULL,
    approver_id TEXT NOT NULL,
    digest BYTEA NOT NULL,
    approval_eligible BOOLEAN NOT NULL DEFAULT true CHECK (approval_eligible),
    operation_id UUID NOT NULL UNIQUE,
    consumed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    UNIQUE(plan_id,plan_revision),
    FOREIGN KEY(plan_id,plan_revision,approver_id,digest,approval_eligible)
        REFERENCES ai_plans(id,revision,owner_id,digest,approval_eligible)
);

CREATE FUNCTION ai_guard_approval() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    deadline TIMESTAMPTZ;
BEGIN
    IF TG_OP<>'INSERT' THEN
        RAISE EXCEPTION 'AI approvals are single use';
    END IF;
    SELECT expires_at INTO deadline FROM ai_plans WHERE id=NEW.plan_id AND ciphertext IS NOT NULL FOR UPDATE;
    -- WHERE predicates can be evaluated before waiting for the lock.
    NEW.consumed_at := clock_timestamp();
    IF NOT FOUND OR deadline<=NEW.consumed_at THEN
        RAISE EXCEPTION 'AI preview unavailable';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER ai_approval_immutable BEFORE INSERT OR UPDATE OR DELETE ON ai_approvals
    FOR EACH ROW EXECUTE FUNCTION ai_guard_approval();
