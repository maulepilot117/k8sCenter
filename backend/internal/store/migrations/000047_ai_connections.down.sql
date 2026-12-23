LOCK TABLE ai_connections, ai_credentials, ai_models, ai_connection_operations, ai_audit_events
    IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_connections)
        OR EXISTS (SELECT FROM ai_credentials)
        OR EXISTS (SELECT FROM ai_models)
        OR EXISTS (SELECT FROM ai_connection_operations)
        OR EXISTS (SELECT FROM ai_audit_events WHERE action IN (
            'connection.create','connection.update','connection.revoke')) THEN
        RAISE EXCEPTION 'AI connections or connection audit events exist. Disable AI and retain the schema.';
    END IF;
END $$;

DROP TABLE ai_connection_operations, ai_models, ai_credentials, ai_connections;

-- The guard preserves audit history that requires the wider vocabulary.
ALTER TABLE ai_audit_events DROP CONSTRAINT ai_audit_events_action_check,
    ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
        'dispatch','policy.replace','eligibility.check','retention.update'));
