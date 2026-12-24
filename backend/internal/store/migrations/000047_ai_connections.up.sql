ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
    ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
        'dispatch','policy.replace','eligibility.check','retention.update',
        'connection.create','connection.update','connection.revoke'));

CREATE TABLE ai_connections (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id TEXT NOT NULL CHECK (octet_length(owner_id) BETWEEN 1 AND 1024),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    shared BOOLEAN NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN (
        'openai','anthropic','gemini','azure-openai','bedrock','vertex-ai',
        'ollama','lm-studio','vllm','openrouter','litellm','custom')),
    endpoint TEXT NOT NULL CHECK (octet_length(endpoint) BETWEEN 1 AND 4096),
    trust_ref TEXT NOT NULL DEFAULT '' CHECK (octet_length(trust_ref) <= 1024),
    allow_personal BOOLEAN NOT NULL DEFAULT FALSE,
    template_id UUID REFERENCES ai_connections(id),
    template_revision BIGINT NOT NULL DEFAULT 0,
    revoked BOOLEAN NOT NULL DEFAULT FALSE,
    revoked_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((shared AND template_id IS NULL AND template_revision = 0) OR
           (NOT shared AND NOT allow_personal AND template_id IS NOT NULL
            AND template_id <> id AND template_revision > 0)),
    CHECK (revoked OR revoked_by IS NULL),
    UNIQUE (id,revision)
);
CREATE INDEX ai_connections_owner ON ai_connections (shared,owner_id,id) WHERE NOT revoked;
CREATE INDEX ai_connections_parent ON ai_connections (template_id) WHERE NOT revoked;

-- Revision foreign keys force invalidation before a destination changes.
CREATE TABLE ai_credentials (
    connection_id UUID PRIMARY KEY,
    connection_revision BIGINT NOT NULL,
    key_version INTEGER NOT NULL CHECK (key_version > 0),
    ciphertext BYTEA NOT NULL CHECK (octet_length(ciphertext) > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (connection_id,connection_revision) REFERENCES ai_connections(id,revision)
);
CREATE INDEX ai_credentials_rotation ON ai_credentials (key_version,connection_id);

CREATE TABLE ai_models (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    connection_id UUID NOT NULL,
    connection_revision BIGINT NOT NULL,
    model TEXT NOT NULL CHECK (octet_length(model) BETWEEN 1 AND 1024),
    streaming BOOLEAN,
    tools BOOLEAN,
    structured_output BOOLEAN,
    context_limit BIGINT CHECK (context_limit > 0),
    usage_support BOOLEAN,
    observed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (connection_id,model),
    FOREIGN KEY (connection_id,connection_revision) REFERENCES ai_connections(id,revision)
);

-- Keep receipts across revisions and revocations so a delayed create retry
-- cannot create a second route. No credential or credential hash is stored.
CREATE TABLE ai_connection_operations (
    actor_id TEXT NOT NULL CHECK (octet_length(actor_id) BETWEEN 1 AND 1024),
    operation_id UUID NOT NULL,
    connection_id UUID NOT NULL REFERENCES ai_connections(id),
    result_revision BIGINT NOT NULL CHECK (result_revision > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (actor_id,operation_id)
);
