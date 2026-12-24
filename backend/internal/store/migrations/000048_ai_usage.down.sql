LOCK TABLE ai_budgets, ai_reservations IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_budgets) OR EXISTS (SELECT FROM ai_reservations) THEN
        RAISE EXCEPTION 'AI budgets or reservations exist. Disable AI and retain the schema.';
    END IF;
END $$;
DROP TABLE ai_reservations, ai_budgets;
