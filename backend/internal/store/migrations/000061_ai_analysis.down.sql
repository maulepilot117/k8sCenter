LOCK TABLE ai_agents, ai_agent_revisions, ai_agent_runs, ai_knowledge_content IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_knowledge_content WHERE annotated)
        OR EXISTS (SELECT FROM ai_agent_runs WHERE agent_id IN ('security','compliance','cost-optimization'))
        OR EXISTS (SELECT FROM ai_agent_revisions WHERE agent_id IN ('security','compliance','cost-optimization')
            AND (revision<>1 OR operation_id IS NOT NULL))
        OR (SELECT count(*) FROM ai_agents WHERE id IN ('security','compliance','cost-optimization') AND owner_id='system'
            AND head=1 AND active=1 AND disable_epoch=0)<>3 THEN
        RAISE EXCEPTION 'Cannot discard annotated knowledge or specialist history';
    END IF;
END $$;
ALTER TABLE ai_knowledge_content DROP COLUMN annotated;
ALTER TABLE ai_agent_revisions DISABLE TRIGGER ai_agent_revision_immutable;
DELETE FROM ai_agent_revisions WHERE agent_id IN ('security','compliance','cost-optimization') AND revision=1;
DELETE FROM ai_agents WHERE id IN ('security','compliance','cost-optimization');
SET CONSTRAINTS ALL IMMEDIATE;
ALTER TABLE ai_agent_revisions ENABLE TRIGGER ai_agent_revision_immutable;
ALTER TABLE ai_agent_revisions DROP CONSTRAINT ai_agent_revisions_check,
 ADD CONSTRAINT ai_agent_revisions_check CHECK (
    (agent_id IN ('general','sre','deployment','networking','storage') AND revision=1 AND publisher_id='system'
     AND state='published' AND disable_epoch=0 AND operation_id IS NULL
     AND ciphertext IS NULL AND key_version IS NULL) OR
    (operation_id IS NOT NULL AND ciphertext IS NOT NULL
     AND octet_length(ciphertext) BETWEEN 1 AND 262144
     AND key_version IS NOT NULL AND key_version>0)
);
