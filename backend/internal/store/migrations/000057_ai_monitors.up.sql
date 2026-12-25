ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
 ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
 'dispatch','policy.replace','eligibility.check','retention.update',
 'connection.create','connection.update','connection.revoke','connection.test','budget.create',
 'consent.approve','probe.approve','investigation.stop',
 'investigation.create','investigation.message','investigation.handoff','investigation.delete','plan.preview','plan.approve','plan.execute',
 'agent.draft','agent.clone','agent.test','agent.publish','agent.disable','agent.rollback','agent.model.import',
 'monitor.write','monitor.read','monitor.trigger','monitor.approve'));

ALTER TABLE ai_consents DROP CONSTRAINT ai_consents_purpose_check,
    ADD CONSTRAINT ai_consents_purpose_check CHECK (
        purpose IN ('investigation','probe') OR (purpose='monitor' AND strict));
CREATE UNIQUE INDEX ai_monitor_consent ON ai_consents(job_id) WHERE purpose='monitor';

-- Definitions are configuration. Keep disablement possible even at quota.
CREATE TABLE ai_monitors (
    id UUID PRIMARY KEY,
    owner_id TEXT NOT NULL CHECK (owner_id <> ''),
    cluster_id TEXT NOT NULL CHECK (cluster_id <> ''),
    state TEXT NOT NULL CHECK (state IN ('draft','active','disabled','suspended')),
    revision BIGINT NOT NULL CHECK (revision > 0),
    ciphertext BYTEA NOT NULL CHECK (octet_length(ciphertext) BETWEEN 1 AND 131072),
    key_version INTEGER NOT NULL CHECK (key_version > 0),
    -- Disabled definitions keep the slot until edited or reassigned.
    delegation_hash BYTEA NOT NULL CHECK (octet_length(delegation_hash)=32),
    UNIQUE (cluster_id,delegation_hash)
);
CREATE INDEX ai_monitor_owner ON ai_monitors(cluster_id,owner_id,id);
CREATE INDEX ai_monitor_rotation ON ai_monitors(key_version,id);

-- Keep a receipt even when a different event was suppressed by cooldown.
-- An exact replay can never turn into a new run after cooldown elapses.
CREATE TABLE ai_monitor_events (
    monitor_id UUID NOT NULL REFERENCES ai_monitors(id),
    event_hash BYTEA NOT NULL CHECK (octet_length(event_hash)=32),
    job_id UUID UNIQUE REFERENCES ai_jobs(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (monitor_id,event_hash)
);
CREATE INDEX ai_monitor_cooldown ON ai_monitor_events(monitor_id,created_at DESC) WHERE job_id IS NOT NULL;
CREATE INDEX ai_monitor_suppressed ON ai_monitor_events(created_at) WHERE job_id IS NULL;

-- The queue owns the deadline, status, scope and lease. Retain a small
-- routing record after erasing private event details and findings.
CREATE TABLE ai_monitor_runs (
    job_id UUID PRIMARY KEY REFERENCES ai_monitor_events(job_id),
    dispatch_epoch BIGINT NOT NULL DEFAULT 0 CHECK (dispatch_epoch >= 0),
    monitor_id UUID NOT NULL REFERENCES ai_monitors(id),
    revision BIGINT NOT NULL CHECK (revision > 0),
    held BOOLEAN NOT NULL,
    approved BOOLEAN NOT NULL DEFAULT false CHECK (NOT approved OR held),
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    ciphertext BYTEA CHECK (octet_length(ciphertext) BETWEEN 1 AND 131072),
    key_version INTEGER CHECK (key_version > 0),
    CHECK ((ciphertext IS NULL) = (key_version IS NULL))
);
CREATE INDEX ai_monitor_runs_rotation ON ai_monitor_runs(key_version,job_id) WHERE ciphertext IS NOT NULL;
CREATE INDEX ai_monitor_runs_expiry ON ai_monitor_runs(created_at,job_id) WHERE ciphertext IS NOT NULL;
CREATE TRIGGER ai_charge AFTER INSERT OR UPDATE OF ciphertext,key_version OR DELETE ON ai_monitor_runs
    FOR EACH ROW EXECUTE FUNCTION ai_charge_content();
CREATE INDEX ai_monitor_runs_recent ON ai_monitor_runs(monitor_id,revision,created_at DESC,job_id) WHERE ciphertext IS NOT NULL;
