-- Fence writers across the one-time backfill and trigger installation.
-- Only encrypted content is charged. Audit, configuration (including agent
-- disablement), operation receipts and accounting remain usable at capacity.
LOCK TABLE ai_jobs, ai_job_events, ai_threads, ai_plans
    IN SHARE ROW EXCLUSIVE MODE;

-- Persist an aborted worker save without growing the last encrypted snapshot.
ALTER TABLE ai_threads ADD COLUMN quota_refused boolean NOT NULL DEFAULT false;

-- Preserve job identity, consent references and replay protection when
-- maintenance erases an expired terminal input. Live jobs require both fields.
ALTER TABLE ai_jobs
    ALTER COLUMN ciphertext DROP NOT NULL,
    ALTER COLUMN key_version DROP NOT NULL,
    ADD CONSTRAINT ai_job_content CHECK (
        (ciphertext IS NOT NULL AND key_version IS NOT NULL) OR
        (ciphertext IS NULL AND key_version IS NULL AND
         status IN ('completed','failed','expired','uncertain','canceled'))
    );
CREATE INDEX ai_job_content_expiry ON ai_jobs(created_at,id)
    WHERE ciphertext IS NOT NULL AND status IN ('completed','failed','expired','uncertain','canceled');

CREATE TABLE ai_content_quota (
    singleton BOOLEAN PRIMARY KEY DEFAULT TRUE CHECK (singleton),
    used_bytes BIGINT NOT NULL CHECK (used_bytes >= 0),
    limit_bytes BIGINT NOT NULL DEFAULT 268435456 CHECK (limit_bytes >= 0)
);

-- Match Append's allowance for a ten-digit key version. Key rotation can
-- therefore proceed even when growth is blocked. Erased rows cost zero.
CREATE FUNCTION ai_content_bytes(payload bytea, version integer) RETURNS integer
LANGUAGE sql IMMUTABLE AS $$
    SELECT coalesce(octet_length(payload) + 10 - length(version::text), 0)
$$;

INSERT INTO ai_content_quota (used_bytes)
SELECT coalesce(sum(bytes),0) FROM (
    SELECT ai_content_bytes(ciphertext,key_version) AS bytes FROM ai_jobs
    UNION ALL SELECT ai_content_bytes(ciphertext,key_version) FROM ai_job_events
    UNION ALL SELECT ai_content_bytes(ciphertext,key_version) FROM ai_threads
    UNION ALL SELECT ai_content_bytes(ciphertext,key_version) FROM ai_plans
) AS content;

-- AFTER avoids charging INSERT ... ON CONFLICT DO NOTHING. The singleton
-- UPDATE serializes across every table and sees the latest committed total.
-- Raising aborts the whole admission, including earlier writes and charges.
CREATE FUNCTION ai_charge_content() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    delta integer;
    used bigint;
    cap bigint;
BEGIN
    delta := ai_content_bytes(NEW.ciphertext,NEW.key_version)
           - ai_content_bytes(OLD.ciphertext,OLD.key_version);
    IF delta <> 0 THEN
        UPDATE ai_content_quota SET used_bytes = used_bytes + delta
            WHERE singleton RETURNING used_bytes,limit_bytes INTO STRICT used,cap;
        -- Existing bytes may exceed a newly lowered cap. Never block cleanup.
        IF delta > 0 AND cap > 0 AND used > cap THEN
            RAISE EXCEPTION 'AI content quota exceeded' USING ERRCODE = 'KC056';
        END IF;
    END IF;
    RETURN NULL;
END $$;

CREATE TRIGGER ai_charge AFTER INSERT OR UPDATE OF ciphertext,key_version OR DELETE ON ai_jobs
    FOR EACH ROW EXECUTE FUNCTION ai_charge_content();
CREATE TRIGGER ai_charge AFTER INSERT OR UPDATE OF ciphertext,key_version OR DELETE ON ai_job_events
    FOR EACH ROW EXECUTE FUNCTION ai_charge_content();
CREATE TRIGGER ai_charge AFTER INSERT OR UPDATE OF ciphertext,key_version OR DELETE ON ai_threads
    FOR EACH ROW EXECUTE FUNCTION ai_charge_content();
CREATE TRIGGER ai_charge AFTER INSERT OR UPDATE OF ciphertext,key_version OR DELETE ON ai_plans
    FOR EACH ROW EXECUTE FUNCTION ai_charge_content();
