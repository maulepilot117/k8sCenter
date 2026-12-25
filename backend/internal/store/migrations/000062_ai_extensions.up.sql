-- A review is never edited or reactivated. A new approval gets a new ID.
CREATE TABLE ai_mcp_tools (
    id uuid PRIMARY KEY,
    binding_id uuid NOT NULL REFERENCES clusters(ai_binding_id) ON DELETE CASCADE,
    generation text NOT NULL CHECK (generation <> ''),
    endpoint text NOT NULL CHECK (endpoint LIKE 'https://%' AND octet_length(endpoint) <= 2048),
    server_name text NOT NULL CHECK (server_name <> ''),
    server_version text NOT NULL CHECK (server_version <> ''),
    server_actors text[] NOT NULL,
    tool_actors text[] NOT NULL CHECK (server_actors && tool_actors),
    server_review text NOT NULL CHECK (length(server_review) BETWEEN 1 AND 256),
    tool_review text NOT NULL CHECK (length(tool_review) BETWEEN 1 AND 256),
    definition json NOT NULL CHECK (json_typeof(definition) = 'object'),
    name text NOT NULL CHECK (name <> '' AND definition->>'name' IS NOT DISTINCT FROM name),
    protocol text NOT NULL CHECK (protocol <> ''),
    digest text NOT NULL CHECK (digest ~ '^[a-f0-9]{64}$'),
    state text NOT NULL DEFAULT 'active' CHECK (state IN ('active','disabled','quarantined')),
    reviewer text NOT NULL CHECK (reviewer <> ''),
    reviewed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    changed_by text,
    changed_at timestamptz,
    CHECK ((state = 'active') = (changed_by IS NULL) AND (state = 'active') = (changed_at IS NULL))
);
CREATE UNIQUE INDEX ai_mcp_active ON ai_mcp_tools(binding_id,generation,endpoint,name) WHERE state='active';
CREATE INDEX ai_mcp_history ON ai_mcp_tools(binding_id,generation,reviewed_at DESC,id);

-- Keep a non-secret edit revision across revocation and sign-in changes.
-- A draft opened before the first enrollment must not survive a save/revoke.
CREATE TABLE ai_mcp_credential_edits (
    tool_id uuid NOT NULL REFERENCES ai_mcp_tools(id) ON DELETE CASCADE,
    actor_id text NOT NULL CHECK (actor_id <> ''),
    revision bigint NOT NULL CHECK (revision > 0),
    PRIMARY KEY (tool_id,actor_id)
);

-- A credential replacement deletes the old version and its pending consents.
-- Sequence values remain unique across revocation and re-enrollment.
CREATE TABLE ai_mcp_credentials (
    tool_id uuid NOT NULL REFERENCES ai_mcp_tools(id) ON DELETE CASCADE,
    actor_id text NOT NULL CHECK (actor_id <> ''),
    login_hash bytea NOT NULL CHECK (octet_length(login_hash) = CASE WHEN actor_id LIKE 'ldap:%' THEN 32 ELSE 0 END),
    version bigint GENERATED ALWAYS AS IDENTITY,
    ciphertext bytea NOT NULL CHECK (octet_length(ciphertext) > 0),
    key_version integer NOT NULL CHECK (key_version > 0),
    PRIMARY KEY (tool_id,actor_id),
    UNIQUE (tool_id,actor_id,version)
);
CREATE INDEX ai_mcp_rotation ON ai_mcp_credentials(key_version,tool_id,actor_id);

CREATE TABLE ai_mcp_previews (
    nonce uuid PRIMARY KEY,
    tool_id uuid NOT NULL,
    actor_id text NOT NULL,
    credential_version bigint NOT NULL,
    session_hash bytea NOT NULL CHECK (octet_length(session_hash)=32),
    cluster_id text NOT NULL,
    policy_revision bigint NOT NULL CHECK (policy_revision >= 0),
    digest text NOT NULL CHECK (digest ~ '^[a-f0-9]{64}$'),
    expires_at timestamptz NOT NULL DEFAULT clock_timestamp() + interval '2 minutes',
    FOREIGN KEY (tool_id,actor_id,credential_version) REFERENCES ai_mcp_credentials(tool_id,actor_id,version) ON DELETE CASCADE
);
CREATE INDEX ai_mcp_pending ON ai_mcp_previews(actor_id,cluster_id);
CREATE INDEX ai_mcp_expire ON ai_mcp_previews(expires_at);

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import',
 'monitor.write','monitor.read','monitor.trigger','monitor.approve','operations.pause','operations.resume','knowledge.read','knowledge.write',
 'mcp.review','mcp.read','mcp.disable','mcp.credential','mcp.preview','mcp.invoke','mcp.quarantine'));
