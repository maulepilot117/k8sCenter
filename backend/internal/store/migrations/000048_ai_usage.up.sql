-- Windows are immutable. A blank selector includes all values on that axis.
CREATE TABLE ai_budgets (
    id UUID PRIMARY KEY,
    actor_id TEXT NOT NULL DEFAULT '',
    binding_id TEXT NOT NULL DEFAULT '',
    route_id TEXT NOT NULL DEFAULT '',
    agent_id TEXT NOT NULL DEFAULT '',
    model TEXT NOT NULL DEFAULT '',
    starts_at TIMESTAMPTZ NOT NULL CHECK (isfinite(starts_at)),
    ends_at TIMESTAMPTZ NOT NULL CHECK (isfinite(ends_at) AND ends_at > starts_at),
    calls BIGINT NOT NULL CHECK (calls > 0),
    bytes BIGINT NOT NULL CHECK (bytes > 0),
    tokens BIGINT NOT NULL CHECK (tokens > 0),
    cost_micros BIGINT CHECK (cost_micros >= 0),
    currency TEXT NOT NULL DEFAULT '',
    CHECK ((cost_micros IS NULL AND currency = '') OR
           (cost_micros IS NOT NULL AND currency COLLATE "C" ~ '^[A-Z]{3}$'))
);
CREATE INDEX ai_budgets_expiry ON ai_budgets (ends_at);
CREATE INDEX ai_budgets_actor ON ai_budgets (actor_id, ends_at);

-- Retention can prune audit events independently. Admission verifies and
-- locks the attempt before copying just the immutable accounting dimensions.
CREATE TABLE ai_reservations (
    attempt_id UUID PRIMARY KEY,
    actor_id TEXT NOT NULL CHECK (actor_id <> ''),
    cluster_id TEXT NOT NULL CHECK (cluster_id <> ''),
    binding_id TEXT NOT NULL CHECK (binding_id <> ''),
    route_id TEXT NOT NULL CHECK (route_id <> ''),
    route_revision BIGINT NOT NULL CHECK (route_revision > 0),
    agent_id TEXT NOT NULL CHECK (agent_id <> ''),
    agent_revision BIGINT NOT NULL CHECK (agent_revision > 0),
    model TEXT NOT NULL CHECK (model <> ''),
    policy_revision BIGINT NOT NULL CHECK (policy_revision > 0),
    reserved_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    max_bytes BIGINT NOT NULL CHECK (max_bytes > 0),
    max_input_tokens BIGINT NOT NULL CHECK (max_input_tokens > 0),
    max_output_tokens BIGINT NOT NULL CHECK (max_output_tokens > 0),
    CHECK (max_input_tokens <= 9223372036854775807 - max_output_tokens),
    max_cost_micros BIGINT CHECK (max_cost_micros >= 0),
    currency TEXT NOT NULL DEFAULT '',
    settled_at TIMESTAMPTZ,
    actual_bytes BIGINT CHECK (actual_bytes BETWEEN 0 AND max_bytes),
    actual_input_tokens BIGINT CHECK (actual_input_tokens BETWEEN 0 AND max_input_tokens),
    actual_output_tokens BIGINT CHECK (actual_output_tokens BETWEEN 0 AND max_output_tokens),
    actual_cost_micros BIGINT CHECK (actual_cost_micros >= 0 AND
        (max_cost_micros IS NULL OR actual_cost_micros <= max_cost_micros)),
    CHECK ((max_cost_micros IS NULL AND actual_cost_micros IS NULL AND currency = '') OR
           ((max_cost_micros IS NOT NULL OR actual_cost_micros IS NOT NULL) AND currency COLLATE "C" ~ '^[A-Z]{3}$')),
    CHECK (settled_at IS NOT NULL OR (actual_bytes IS NULL AND actual_input_tokens IS NULL
            AND actual_output_tokens IS NULL AND actual_cost_micros IS NULL))
);
CREATE INDEX ai_reservations_actor ON ai_reservations (actor_id, reserved_at);
CREATE INDEX ai_reservations_window ON ai_reservations (reserved_at);
CREATE INDEX ai_reservations_pending ON ai_reservations (reserved_at) WHERE settled_at IS NULL;
