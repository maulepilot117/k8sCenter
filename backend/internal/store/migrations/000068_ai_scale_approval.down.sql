LOCK TABLE ai_approvals IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_approvals WHERE scale_session_hash IS NOT NULL) THEN
        RAISE EXCEPTION 'AI scale receipt session bindings exist; retain the additive schema';
    END IF;
END $$;
ALTER TABLE ai_approvals DROP COLUMN scale_session_hash;
