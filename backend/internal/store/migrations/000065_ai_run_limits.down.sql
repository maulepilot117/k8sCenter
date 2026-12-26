LOCK TABLE ai_jobs, ai_consents IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_consents WHERE automatic)
        OR EXISTS (SELECT FROM ai_jobs WHERE pool='interactive' AND status='waiting') THEN
        RAISE EXCEPTION 'Cannot discard automatic consent history or interactive wait limits';
    END IF;
END $$;
ALTER TABLE ai_consents DROP COLUMN automatic;
ALTER TABLE ai_jobs DROP COLUMN waiting_since;
