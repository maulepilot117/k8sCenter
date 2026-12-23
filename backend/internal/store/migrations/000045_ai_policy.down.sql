LOCK TABLE ai_policies, ai_export_grants, ai_policy_operations IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM ai_policies) OR EXISTS (SELECT FROM ai_export_grants)
       OR EXISTS (SELECT FROM ai_policy_operations) THEN
        RAISE EXCEPTION 'AI policies exist. Disable AI and retain the schema.';
    END IF;
END $$;

DROP TABLE ai_export_grants;
DROP TABLE ai_policy_operations;
DROP TABLE ai_policies;
ALTER TABLE clusters DROP COLUMN ai_binding_id;
