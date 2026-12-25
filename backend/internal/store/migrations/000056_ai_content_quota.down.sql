LOCK TABLE ai_jobs, ai_job_events, ai_threads, ai_plans, ai_content_quota
    IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM ai_content_quota WHERE singleton AND limit_bytes=268435456)
       OR EXISTS (SELECT FROM ai_threads WHERE quota_refused)
       OR EXISTS (SELECT FROM ai_jobs WHERE ciphertext IS NULL) THEN
        RAISE EXCEPTION 'Cannot discard AI quota settings, thread quota refusals or expired job identities';
    END IF;
END $$;

DROP TRIGGER ai_charge ON ai_jobs;
DROP TRIGGER ai_charge ON ai_job_events;
DROP TRIGGER ai_charge ON ai_threads;
DROP TRIGGER ai_charge ON ai_plans;
DROP FUNCTION ai_charge_content();
DROP FUNCTION ai_content_bytes(bytea,integer);
DROP TABLE ai_content_quota;
ALTER TABLE ai_threads DROP COLUMN quota_refused;
DROP INDEX ai_job_content_expiry;
ALTER TABLE ai_jobs
    DROP CONSTRAINT ai_job_content,
    ALTER COLUMN ciphertext SET NOT NULL,
    ALTER COLUMN key_version SET NOT NULL;
