-- Only the state may change after publication. Registration replacement
-- cannot grant access to an old revision, even under the same cluster ID.
CREATE TABLE ai_workflows (
    binding_id uuid NOT NULL REFERENCES clusters(ai_binding_id) ON DELETE CASCADE,
    generation text NOT NULL CHECK (generation <> ''),
    id text NOT NULL CHECK (id ~ '^[a-z][a-z0-9-]{0,47}$'),
    version integer NOT NULL CHECK (version > 0),
    actors text[] NOT NULL CHECK (cardinality(actors) BETWEEN 1 AND 64),
    budget integer NOT NULL CHECK (budget BETWEEN 1 AND 300),
    steps json NOT NULL CHECK (json_array_length(steps) BETWEEN 1 AND 20),
    reviewer text NOT NULL CHECK (reviewer <> ''),
    state text NOT NULL DEFAULT 'active' CHECK (state IN ('active','disabled','superseded')),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (binding_id,generation,id,version)
);
CREATE UNIQUE INDEX ai_workflows_active ON ai_workflows(binding_id,generation,id) WHERE state='active';
CREATE INDEX ai_workflows_history ON ai_workflows(binding_id,generation,created_at DESC,id,version DESC);

-- Credentials are only monotonically increasing version numbers. Step
-- lineage is the first next_step entries of the immutable revision.
CREATE TABLE ai_workflow_runs (
    id uuid PRIMARY KEY,
    binding_id uuid NOT NULL,
    generation text NOT NULL,
    workflow_id text NOT NULL,
    version integer NOT NULL,
    cluster_id text NOT NULL,
    actor_id text NOT NULL CHECK (actor_id <> ''),
    session_hash bytea NOT NULL CHECK (octet_length(session_hash)=32),
    policy_revision bigint NOT NULL CHECK (policy_revision >= 0),
    credentials jsonb NOT NULL CHECK (jsonb_typeof(credentials)='object'),
    state text NOT NULL DEFAULT 'ready' CHECK (state IN ('ready','running','paused','completed','cancelled','failed','expired')),
    epoch bigint NOT NULL DEFAULT 1 CHECK (epoch > 0),
    next_step integer NOT NULL DEFAULT 0 CHECK (next_step BETWEEN 0 AND 20),
    spent integer NOT NULL DEFAULT 0 CHECK (spent BETWEEN 0 AND 300),
    created_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    expires_at timestamptz NOT NULL DEFAULT statement_timestamp()+interval '30 minutes',
    lease_until timestamptz,
    ciphertext bytea,
    key_version integer CHECK (key_version > 0),
    FOREIGN KEY (binding_id,generation,workflow_id,version)
        REFERENCES ai_workflows(binding_id,generation,id,version) ON DELETE CASCADE,
    CHECK (expires_at=created_at+interval '30 minutes'),
    CHECK ((state='running')=(lease_until IS NOT NULL)),
    CHECK (lease_until<=expires_at),
    CHECK ((ciphertext IS NULL)=(key_version IS NULL))
);
CREATE INDEX ai_workflow_history ON ai_workflow_runs(binding_id,generation,actor_id,session_hash,created_at DESC,id);
CREATE INDEX ai_workflow_expiry ON ai_workflow_runs(expires_at) WHERE ciphertext IS NOT NULL OR state IN ('ready','paused','running');
CREATE INDEX ai_workflow_leases ON ai_workflow_runs(lease_until) WHERE state='running';
CREATE INDEX ai_workflow_retention ON ai_workflow_runs(created_at);
CREATE INDEX ai_workflow_rotation ON ai_workflow_runs(key_version,id) WHERE key_version IS NOT NULL;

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
