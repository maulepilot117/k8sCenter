-- Installation-wide audit metadata survives removal of a user, cluster or
-- content record. Only the paired events reference one another.
CREATE TABLE ai_audit_events (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    occurred_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    attempt_id UUID NOT NULL,
    operation_id UUID NOT NULL,
    actor_id TEXT NOT NULL CHECK (octet_length(actor_id) BETWEEN 1 AND 1024),
    approver_id TEXT NOT NULL DEFAULT '',
    cluster_id TEXT NOT NULL DEFAULT '',
    binding_id TEXT NOT NULL DEFAULT '',
    action TEXT NOT NULL CHECK (action IN ('dispatch','policy.replace','eligibility.check','retention.update')),
    phase TEXT NOT NULL CHECK (phase IN ('attempt','outcome')),
    verdict TEXT NOT NULL DEFAULT '' CHECK (verdict IN ('','allow','deny')),
    outcome TEXT NOT NULL DEFAULT '',
    agent_id TEXT NOT NULL DEFAULT '',
    agent_rev BIGINT NOT NULL DEFAULT 0 CHECK (agent_rev >= 0),
    route_id TEXT NOT NULL DEFAULT '',
    route_rev BIGINT NOT NULL DEFAULT 0 CHECK (route_rev >= 0),
    model TEXT NOT NULL DEFAULT '',
    policy_rev BIGINT NOT NULL DEFAULT 0 CHECK (policy_rev >= 0),
    tool TEXT NOT NULL DEFAULT '',
    target TEXT NOT NULL DEFAULT '',
    input_tokens BIGINT NOT NULL DEFAULT 0 CHECK (input_tokens >= 0),
    output_tokens BIGINT NOT NULL DEFAULT 0 CHECK (output_tokens >= 0),
    CHECK ((phase = 'attempt' AND outcome = '') OR
           (phase = 'outcome' AND outcome IN ('success','failure','denied','conflict'))),
    UNIQUE (attempt_id, phase),
    -- Only outcomes have a parent. The FK prevents orphaned outcomes even
    -- when an insert races a retention pass.
    parent_phase TEXT GENERATED ALWAYS AS (CASE WHEN phase = 'outcome' THEN 'attempt' END) STORED,
    UNIQUE (attempt_id, phase, actor_id, action, operation_id),
    FOREIGN KEY (attempt_id, parent_phase, actor_id, action, operation_id)
        REFERENCES ai_audit_events (attempt_id, phase, actor_id, action, operation_id)
);
CREATE INDEX ai_audit_time ON ai_audit_events (occurred_at, id);
CREATE INDEX ai_audit_actor ON ai_audit_events (actor_id, occurred_at, id);
CREATE INDEX ai_audit_action ON ai_audit_events (action, occurred_at, id);
CREATE INDEX ai_audit_operation ON ai_audit_events (operation_id, occurred_at, id);
CREATE INDEX ai_audit_cluster ON ai_audit_events (cluster_id, occurred_at, id);

CREATE TABLE ai_retention (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    days INTEGER NOT NULL DEFAULT 90 CHECK (days BETWEEN 1 AND 3650),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0)
);
INSERT INTO ai_retention DEFAULT VALUES;

-- Only the minimum write version is shared. All key material stays outside
-- the database. A row lock serializes grant writers with rotation batches.
CREATE TABLE ai_key_state (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    version INTEGER NOT NULL DEFAULT 1 CHECK (version > 0)
);
INSERT INTO ai_key_state DEFAULT VALUES;
