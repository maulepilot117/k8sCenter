-- Requires a maintenance window with both listeners offline. Never run
-- against a restored snapshot in place of quarantine-restored-access.sql.
DO $repin$
DECLARE
    expected uuid := current_setting('kc.installation')::uuid;
    prior text := current_setting('kc.previous_digest');
    next_revision bigint;
    receipt uuid := gen_random_uuid();
BEGIN
    IF current_setting('kc.confirm') IS DISTINCT FROM 'repin-stopped-hub' THEN
        RAISE EXCEPTION 'explicit repin confirmation required';
    END IF;
    IF EXISTS (SELECT FROM pg_stat_activity WHERE datname=current_database()
               AND backend_type='client backend' AND pid<>pg_backend_pid()) THEN
        RAISE EXCEPTION 'disconnect other clients before repinning';
    END IF;
    UPDATE access_state SET pilot_config_digest=NULL, revision=revision+1
        WHERE installation_id=expected AND pilot_enabled AND encode(pilot_config_digest,'hex')=prior
        RETURNING revision INTO STRICT next_revision;
    DELETE FROM access_sessions;
    DELETE FROM access_oidc_flows;
    DELETE FROM step_up_grants;
    DELETE FROM webauthn_ceremonies;
    DELETE FROM access_previews;
    UPDATE enrollment_links SET superseded_at=now() WHERE used_at IS NULL AND superseded_at IS NULL;
    WITH bumped AS (
        UPDATE access_targets SET desired_revision=next_revision
            RETURNING target_id,generation,desired_revision
    ) INSERT INTO access_work(target_id,generation,revision) SELECT * FROM bumped;
    INSERT INTO access_changes(actor,request_id,preview_id,revision,committed_at,review)
        VALUES ('system:offline-repin',gen_random_uuid(),receipt,next_revision,now(),
          jsonb_build_object('ID',receipt,'Actor','system:offline-repin','Revision',next_revision-1,
            'Change',jsonb_build_object('Reason','Offline settings change. Previous sessions and observations retired.')));
END
$repin$;
