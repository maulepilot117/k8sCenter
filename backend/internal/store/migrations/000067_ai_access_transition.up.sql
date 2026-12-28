-- Minimal durable audit and retry evidence. Never copy grants or credentials.
CREATE TABLE ai_access_transition_receipts (
    binding_id uuid NOT NULL,
    actor_id text NOT NULL CHECK (actor_id <> ''),
    operation_id uuid NOT NULL,
    grant_id uuid NOT NULL,
    assignment_id text NOT NULL,
    reverse boolean NOT NULL,
    changes text[] NOT NULL,
    request_hash bytea NOT NULL CHECK (octet_length(request_hash)=32),
    result_revision bigint NOT NULL CHECK (result_revision>1),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (binding_id, actor_id, operation_id)
);
