LOCK TABLE ai_key_state, ai_export_grants, ai_retention, ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_export_grants)
       OR NOT EXISTS (SELECT FROM ai_key_state WHERE version = 1) THEN
        RAISE EXCEPTION 'AI grants or key rotation state exist. Disable AI and retain the schema.';
    END IF;
    IF EXISTS (SELECT FROM ai_audit_events)
       OR NOT EXISTS (SELECT FROM ai_retention WHERE days = 90 AND revision = 1) THEN
        RAISE EXCEPTION 'AI audit history or retention settings exist. Disable AI and retain the schema.';
    END IF;
END $$;
DROP TABLE ai_audit_events;
DROP TABLE ai_retention;
DROP TABLE ai_key_state;
