ALTER TABLE ai_agent_revisions DROP CONSTRAINT ai_agent_revisions_check,
 ADD CONSTRAINT ai_agent_revisions_check CHECK (
    (agent_id IN ('general','sre','deployment','networking','storage','security','compliance','cost-optimization') AND revision=1 AND publisher_id='system'
     AND state='published' AND disable_epoch=0 AND operation_id IS NULL
     AND ciphertext IS NULL AND key_version IS NULL) OR
    (operation_id IS NOT NULL AND ciphertext IS NOT NULL
     AND octet_length(ciphertext) BETWEEN 1 AND 262144
     AND key_version IS NOT NULL AND key_version>0)
);
WITH seed AS (
    INSERT INTO ai_agents(id,owner_id,head,active)
    VALUES ('security','system',1,1),('compliance','system',1,1),('cost-optimization','system',1,1) RETURNING id
)
INSERT INTO ai_agent_revisions(agent_id,revision,state,publisher_id,disable_epoch)
SELECT id,1,'published','system',0 FROM seed;

-- Existing envelopes remain readable. New annotated bodies use a distinct binding.
ALTER TABLE ai_knowledge_content ADD COLUMN annotated boolean NOT NULL DEFAULT false;
