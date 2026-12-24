-- Keep content out of queue records and audit metadata. Expiry is fixed at
-- creation and remains independent of the audit retention setting.
CREATE TABLE ai_threads (
    id UUID PRIMARY KEY,
    owner_id TEXT NOT NULL CHECK (octet_length(owner_id) BETWEEN 1 AND 1024),
    cluster_id TEXT NOT NULL CHECK (octet_length(cluster_id) BETWEEN 1 AND 1024),
    revision BIGINT NOT NULL CHECK (revision > 0),
    created_at TIMESTAMPTZ NOT NULL CHECK (isfinite(created_at)),
    expires_at TIMESTAMPTZ NOT NULL CHECK (expires_at = created_at + interval '720 hours'),
    key_version INTEGER NOT NULL CHECK (key_version > 0),
    ciphertext BYTEA NOT NULL CHECK (octet_length(ciphertext) BETWEEN 1 AND 2097152)
);
CREATE INDEX ai_threads_owner ON ai_threads(owner_id,cluster_id,created_at DESC,id);
CREATE INDEX ai_threads_expiry ON ai_threads(expires_at);
CREATE INDEX ai_threads_rotation ON ai_threads(key_version,id);

ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import'));
