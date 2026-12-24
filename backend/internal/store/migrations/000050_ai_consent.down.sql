LOCK TABLE ai_dispatches, ai_consents, ai_consent_stops, ai_audit_events IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_dispatches) OR EXISTS (SELECT FROM ai_consents)
       OR EXISTS (SELECT FROM ai_consent_stops)
       OR EXISTS (SELECT FROM ai_audit_events WHERE outcome='uncertain' OR
          action IN ('consent.approve','probe.approve','investigation.stop')) THEN
        RAISE EXCEPTION 'AI consents, dispatches, stops or related audit events exist. Disable AI and retain the schema.';
    END IF;
END $$;
DROP TRIGGER ai_dispatch_recovery ON ai_jobs;
DROP FUNCTION ai_recover_dispatch();
ALTER TABLE ai_jobs DROP COLUMN consent_wake;
DROP TABLE ai_dispatches, ai_consents, ai_consent_stops;
DROP FUNCTION ai_keep_dispatch_identity();
ALTER TABLE ai_audit_events
    DROP CONSTRAINT ai_audit_events_action_check,
    ADD CONSTRAINT ai_audit_events_action_check CHECK (action IN (
        'dispatch','policy.replace','eligibility.check','retention.update',
        'connection.create','connection.update','connection.revoke')),
    DROP CONSTRAINT ai_audit_events_check,
    ADD CONSTRAINT ai_audit_events_check CHECK ((phase='attempt' AND outcome='') OR
        (phase='outcome' AND outcome IN ('success','failure','denied','conflict')));
