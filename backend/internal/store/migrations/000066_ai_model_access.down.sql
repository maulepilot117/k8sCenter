LOCK TABLE clusters, ai_connections, ai_policies, ai_model_access, ai_model_defaults,
    ai_consents, ai_model_origins, ai_model_governance IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_model_access) OR EXISTS (SELECT FROM ai_model_defaults)
        OR EXISTS (SELECT FROM ai_consents WHERE access_id IS NOT NULL) THEN
        RAISE EXCEPTION 'Cannot discard model selections or access consent history';
    END IF;
    -- A future upgrade can recover only the current records. Even when another
    -- route still serves an old origin, the original route's budget follows it.
    IF EXISTS (
        SELECT route_id,origin FROM ai_model_origins
        EXCEPT SELECT id,ai_model_origin(endpoint) FROM ai_connections
    ) OR EXISTS (
        SELECT kind,ref FROM ai_model_governance
        EXCEPT (
            SELECT 'registration',id FROM clusters
            UNION SELECT 'registration','local' FROM clusters WHERE is_local
            UNION SELECT 'route',id::text FROM ai_connections
            UNION SELECT 'origin',ai_model_origin(endpoint) FROM ai_connections
        )
    ) THEN
        RAISE EXCEPTION 'Cannot discard model governance or provider history';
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
