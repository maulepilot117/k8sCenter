-- A new registration gets a new identity atomically, including local clusters
-- whose YAML generation is the constant 'local'. No existing grant is inherited.
ALTER TABLE clusters ADD COLUMN ai_binding_id UUID NOT NULL DEFAULT gen_random_uuid() UNIQUE;

CREATE TABLE ai_policies (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    binding_id UUID NOT NULL UNIQUE REFERENCES clusters(ai_binding_id) ON DELETE CASCADE,
    generation TEXT NOT NULL CHECK (generation <> ''),
    owner_id TEXT NOT NULL CHECK (owner_id <> ''),
    revision BIGINT NOT NULL CHECK (revision > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (id, generation)
);
CREATE INDEX ai_policies_owner_idx ON ai_policies (owner_id);

CREATE TABLE ai_export_grants (
    id UUID PRIMARY KEY,
    policy_id UUID NOT NULL,
    generation TEXT NOT NULL,
    route_id TEXT NOT NULL CHECK (route_id <> ''),
    route_revision BIGINT NOT NULL CHECK (route_revision > 0),
    ciphertext BYTEA NOT NULL CHECK (octet_length(ciphertext) > 0),
    key_version INTEGER NOT NULL CHECK (key_version > 0),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (policy_id, generation) REFERENCES ai_policies(id, generation) ON DELETE CASCADE,
    -- One complete set of restrictions per destination. A second grant
    -- must not offer a way around a more restrictive rule.
    UNIQUE (policy_id, generation, route_id, route_revision)
);
CREATE INDEX ai_export_grants_expiry_idx ON ai_export_grants (expires_at);

-- Successful policy replacements are replayable for this registration's
-- lifetime. The fingerprint covers the request, never a plaintext policy.
CREATE TABLE ai_policy_operations (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    binding_id UUID NOT NULL REFERENCES clusters(ai_binding_id) ON DELETE CASCADE,
    actor_id TEXT NOT NULL CHECK (actor_id <> ''),
    operation_id UUID NOT NULL CHECK (operation_id <> '00000000-0000-0000-0000-000000000000'),
    request_hash BYTEA NOT NULL CHECK (octet_length(request_hash) = 32),
    result_revision BIGINT NOT NULL CHECK (result_revision > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (binding_id, actor_id, operation_id)
);
