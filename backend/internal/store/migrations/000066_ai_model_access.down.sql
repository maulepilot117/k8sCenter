LOCK TABLE ai_model_access, ai_model_defaults, ai_consents, ai_connections IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_model_access) OR EXISTS (SELECT FROM ai_model_defaults)
        OR EXISTS (SELECT FROM ai_consents WHERE access_id IS NOT NULL) THEN
        RAISE EXCEPTION 'Cannot discard model selections or access consent history';
    END IF;
END $$;
ALTER TABLE ai_consents DROP CONSTRAINT ai_consent_authority,
    ALTER COLUMN grant_id SET NOT NULL, DROP COLUMN access_id;
DROP TRIGGER ai_track_model_policy ON ai_policies;
DROP FUNCTION ai_track_model_policy();
DROP TABLE ai_model_defaults, ai_model_access;
DROP TRIGGER ai_track_model_origin ON ai_connections;
DROP TABLE ai_model_origins;
DROP FUNCTION ai_track_model_origin();
DROP FUNCTION ai_model_origin(text);
DROP TABLE ai_model_governance;
