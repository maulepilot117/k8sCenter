ALTER TABLE ai_audit_events
    DROP CONSTRAINT ai_audit_events_action_check,
    ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
        'dispatch','policy.replace','eligibility.check','retention.update',
        'connection.create','connection.update','connection.revoke',
        'consent.approve','probe.approve','investigation.stop')),
    DROP CONSTRAINT ai_audit_events_check,
    ADD CONSTRAINT ai_audit_events_check CHECK ((phase='attempt' AND outcome='') OR
        (phase='outcome' AND outcome IN ('success','failure','denied','conflict','uncertain')));

-- Scope lives in the authenticated, rotatable job input. A cluster deletion
-- must revoke future use without deleting the original grant identity.
CREATE TABLE ai_consents (
    id UUID PRIMARY KEY,
    job_id UUID NOT NULL REFERENCES ai_jobs(id),
    grant_id UUID NOT NULL,
    policy_revision BIGINT NOT NULL CHECK (policy_revision>0),
    purpose TEXT NOT NULL CHECK (purpose IN ('investigation','probe')),
    strict BOOLEAN NOT NULL,
    digest BYTEA NOT NULL CHECK (octet_length(digest)=32),
    scope_hash BYTEA NOT NULL CHECK (octet_length(scope_hash)=32),
    stop_key BYTEA NOT NULL CHECK (octet_length(stop_key)=32),
    approved_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    expires_at TIMESTAMPTZ NOT NULL CHECK (isfinite(expires_at) AND expires_at>approved_at
        AND expires_at<=approved_at+interval '15 minutes')
);
CREATE INDEX ai_consents_job ON ai_consents(job_id);
CREATE INDEX ai_consents_expiry ON ai_consents(expires_at);

-- Keep a single pending wakeup on the job itself. A worker can consume it
-- either by dispatching in its current lease or by claiming a paused job.
ALTER TABLE ai_jobs ADD COLUMN consent_wake UUID REFERENCES ai_consents(id);

-- A Stop can precede the first approval. Bind it to an existing owned job
-- and suppress any later approval in the same session and investigation.
CREATE TABLE ai_consent_stops (
    job_id UUID PRIMARY KEY REFERENCES ai_jobs(id),
    operation_id UUID NOT NULL UNIQUE,
    stop_key BYTEA NOT NULL UNIQUE CHECK (octet_length(stop_key)=32),
    stopped_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE ai_dispatches (
    attempt_id UUID PRIMARY KEY REFERENCES ai_reservations(attempt_id),
    consent_id UUID NOT NULL REFERENCES ai_consents(id),
    epoch BIGINT NOT NULL CHECK (epoch>0),
    digest BYTEA NOT NULL CHECK (octet_length(digest)=32),
    started_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    outcome TEXT CHECK (outcome IN ('success','denied','uncertain')),
    completed_at TIMESTAMPTZ,
    CHECK ((outcome IS NULL) = (completed_at IS NULL))
);
CREATE INDEX ai_dispatches_consent ON ai_dispatches(consent_id);
CREATE INDEX ai_dispatches_pending ON ai_dispatches(started_at) WHERE outcome IS NULL;

-- Approval metadata and attempt inputs are append-only. Only one terminal
-- outcome transition is legal, even if two workers try to report a result.
CREATE FUNCTION ai_keep_dispatch_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_TABLE_NAME='ai_dispatches' THEN
        IF OLD.outcome IS NULL AND NEW.outcome IS NOT NULL AND
            (NEW.attempt_id,NEW.consent_id,NEW.epoch,NEW.digest,NEW.started_at) =
            (OLD.attempt_id,OLD.consent_id,OLD.epoch,OLD.digest,OLD.started_at) THEN
            RETURN NEW;
        END IF;
    END IF;
    RAISE EXCEPTION 'AI transfer identity is immutable';
END $$;
CREATE TRIGGER ai_consents_immutable BEFORE UPDATE ON ai_consents
    FOR EACH ROW EXECUTE FUNCTION ai_keep_dispatch_identity();
CREATE TRIGGER ai_dispatches_immutable BEFORE UPDATE ON ai_dispatches
    FOR EACH ROW EXECUTE FUNCTION ai_keep_dispatch_identity();

-- A backend crash can strand an attempt before EndDispatch. Complete it in
-- the very transaction that fences the abandoned job, including an explicit
-- Finish(uncertain). A PR08 transfer without a dispatch is left untouched.
CREATE FUNCTION ai_recover_dispatch() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE ai_dispatches SET outcome='uncertain', completed_at=clock_timestamp()
    WHERE attempt_id=NEW.attempt_id AND outcome IS NULL;
    IF NOT FOUND THEN
        RETURN NEW;
    END IF;

    -- NULL measurements retain every original budget hold.
    UPDATE ai_reservations SET settled_at=clock_timestamp()
    WHERE attempt_id=NEW.attempt_id AND settled_at IS NULL;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Missing pending AI reservation';
    END IF;
    INSERT INTO ai_audit_events (
        attempt_id, operation_id, actor_id, approver_id, cluster_id, binding_id, action,
        phase, verdict, outcome, agent_id, agent_rev, route_id, route_rev, model, policy_rev)
    SELECT attempt_id, operation_id, actor_id, approver_id, cluster_id, binding_id, action,
        'outcome', verdict, 'uncertain', agent_id, agent_rev, route_id, route_rev, model, policy_rev
    FROM ai_audit_events WHERE attempt_id=NEW.attempt_id AND phase='attempt' AND action='dispatch';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Missing AI dispatch intent';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER ai_dispatch_recovery AFTER UPDATE OF status ON ai_jobs
    FOR EACH ROW WHEN (NEW.status='uncertain' AND NEW.attempt_id IS NOT NULL)
    EXECUTE FUNCTION ai_recover_dispatch();
