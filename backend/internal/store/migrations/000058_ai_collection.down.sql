LOCK TABLE ai_monitors, ai_monitor_runs, ai_monitor_windows,
    ai_agents, ai_agent_revisions, ai_agent_runs IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_monitors WHERE requires_collection)
        OR EXISTS (SELECT FROM ai_monitor_windows)
        OR EXISTS (SELECT FROM ai_monitor_runs WHERE incident_id IS NOT NULL)
        OR EXISTS (SELECT FROM ai_agent_runs WHERE agent_id IN ('networking','storage'))
        OR EXISTS (SELECT FROM ai_agent_revisions WHERE agent_id IN ('networking','storage')
            AND (revision<>1 OR operation_id IS NOT NULL))
        OR (SELECT count(*) FROM ai_agents WHERE id IN ('networking','storage') AND owner_id='system'
            AND head=1 AND active=1 AND disable_epoch=0)<>2 THEN
        RAISE EXCEPTION 'Cannot discard AI collection, delivery or specialist history';
    END IF;
END $$;
DROP TABLE ai_monitor_windows;
ALTER TABLE ai_monitor_runs DROP COLUMN incident_id;
ALTER TABLE ai_monitors DROP COLUMN requires_collection;
ALTER TABLE mobile_push_devices DROP COLUMN owner_id;
ALTER TABLE ai_agent_revisions DISABLE TRIGGER ai_agent_revision_immutable;
DELETE FROM ai_agent_revisions WHERE agent_id IN ('networking','storage') AND revision=1;
DELETE FROM ai_agents WHERE id IN ('networking','storage');
SET CONSTRAINTS ALL IMMEDIATE;
ALTER TABLE ai_agent_revisions ENABLE TRIGGER ai_agent_revision_immutable;
ALTER TABLE ai_agent_revisions DROP CONSTRAINT ai_agent_revisions_check,
 ADD CONSTRAINT ai_agent_revisions_check CHECK (
    (agent_id IN ('general','sre','deployment') AND revision=1 AND publisher_id='system'
     AND state='published' AND disable_epoch=0 AND operation_id IS NULL
     AND ciphertext IS NULL AND key_version IS NULL) OR
    (operation_id IS NOT NULL AND ciphertext IS NOT NULL
     AND octet_length(ciphertext) BETWEEN 1 AND 262144
     AND key_version IS NOT NULL AND key_version>0)
);
