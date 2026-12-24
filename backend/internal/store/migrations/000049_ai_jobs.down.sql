LOCK TABLE ai_job_requests, ai_job_events, ai_jobs, ai_pool_slots IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_jobs) OR EXISTS (SELECT FROM ai_job_events)
       OR (SELECT count(*) FROM ai_pool_slots) <> 1
       OR NOT EXISTS (SELECT FROM ai_pool_slots WHERE pool='shared' AND capacity=1) THEN
        RAISE EXCEPTION 'AI queue history or custom capacity exists. Disable AI and retain the schema.';
    END IF;
END $$;
DROP TABLE ai_job_requests, ai_job_events, ai_jobs, ai_pool_slots;
