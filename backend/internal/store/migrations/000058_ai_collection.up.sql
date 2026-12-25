ALTER TABLE ai_agent_revisions DROP CONSTRAINT ai_agent_revisions_check,
 ADD CONSTRAINT ai_agent_revisions_check CHECK (
    (agent_id IN ('general','sre','deployment','networking','storage') AND revision=1 AND publisher_id='system'
     AND state='published' AND disable_epoch=0 AND operation_id IS NULL
     AND ciphertext IS NULL AND key_version IS NULL) OR
    (operation_id IS NOT NULL AND ciphertext IS NOT NULL
     AND octet_length(ciphertext) BETWEEN 1 AND 262144
     AND key_version IS NOT NULL AND key_version>0)
);
WITH seed AS (
    INSERT INTO ai_agents(id,owner_id,head,active)
    VALUES ('networking','system',1,1),('storage','system',1,1) RETURNING id
)
INSERT INTO ai_agent_revisions(agent_id,revision,state,publisher_id,disable_epoch)
SELECT id,1,'published','system',0 FROM seed;

-- Existing device registrations lack proof of account ownership.
ALTER TABLE mobile_push_devices ADD COLUMN owner_id TEXT;
ALTER TABLE ai_monitor_runs ADD COLUMN incident_id UUID UNIQUE;
ALTER TABLE ai_monitors ADD COLUMN requires_collection BOOLEAN NOT NULL DEFAULT false;

-- Each revision selects exactly one source and immutable target UID.
-- Only a timestamp and cadence are indexed outside the encrypted definition.
CREATE TABLE ai_monitor_windows (
    monitor_id UUID PRIMARY KEY REFERENCES ai_monitors(id),
    revision BIGINT NOT NULL CHECK (revision > 0),
    activated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    interval_seconds INTEGER NOT NULL CHECK (interval_seconds BETWEEN 60 AND 86400),
    next_at TIMESTAMPTZ NOT NULL,
    window_end TIMESTAMPTZ,
    result TEXT NOT NULL DEFAULT 'pending' CHECK (result IN
        ('pending','collecting','queued','held','paused','suppressed','unavailable','expired'))
);
CREATE INDEX ai_monitor_windows_due ON ai_monitor_windows(next_at, monitor_id);
