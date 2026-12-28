LOCK TABLE ai_access_transition_receipts IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_access_transition_receipts) THEN
        RAISE EXCEPTION 'AI access transition evidence exists; retain the additive schema';
    END IF;
END $$;
DROP TABLE ai_access_transition_receipts;
