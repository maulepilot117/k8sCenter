LOCK TABLE access_state, access_principals, access_groups, access_targets, access_previews, access_changes IN ACCESS EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (SELECT FROM access_state WHERE revision>0)
        OR EXISTS (SELECT FROM access_principals)
        OR EXISTS (SELECT FROM access_groups)
        OR EXISTS (SELECT FROM access_targets)
        OR EXISTS (SELECT FROM access_previews)
        OR EXISTS (SELECT FROM access_changes) THEN
        RAISE EXCEPTION 'Access inventory or history exists. Retain the additive shadow schema.';
    END IF;
END $$;
DROP TABLE access_work, access_changes, access_previews, access_grants, access_catalog,
    access_targets, access_memberships, access_groups, access_principals, access_state;
