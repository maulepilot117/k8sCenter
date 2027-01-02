-- Offline only, on a restored COPY. See docs/central-access-rollout.md.
-- One atomic statement. No automatic regrant, credential replay or legacy fallback.
DO $quarantine$
DECLARE
    expected uuid := current_setting('kc.installation')::uuid;
    watermark bigint := current_setting('kc.watermark')::bigint;
    recovery text := current_setting('kc.admin');
    previous bigint;
    receipt uuid := gen_random_uuid();
    retired jsonb;
BEGIN
    IF current_setting('kc.confirm') IS DISTINCT FROM 'quarantine-restored-copy' THEN
        RAISE EXCEPTION 'explicit restore confirmation required';
    END IF;
    IF EXISTS (SELECT FROM pg_stat_activity WHERE datname=current_database()
               AND backend_type='client backend' AND pid<>pg_backend_pid()) THEN
        RAISE EXCEPTION 'disconnect other clients before recovery';
    END IF;
    SELECT revision INTO STRICT previous FROM access_state
        WHERE installation_id=expected AND pilot_enabled FOR UPDATE;
    IF watermark < previous OR watermark IS NULL THEN
        RAISE EXCEPTION 'external watermark must cover the restored revision';
    END IF;
    IF NOT EXISTS (
        SELECT FROM local_users u JOIN access_principals p ON p.provider='local' AND p.subject=u.id
          JOIN app_settings a ON a.id=1
        WHERE u.id=recovery AND 'admin'=ANY(u.roles) AND NOT p.suspended
          AND ((u.password_phc NOT IN ('','!locked:passkey-only-account-rolled-back')
                AND (NOT a.require_passkeys OR a.passkeys_rp_id=''))
               OR (a.passkeys_rp_id<>'' AND EXISTS (
                    SELECT FROM webauthn_credentials c WHERE c.user_id=u.id AND c.rp_id=a.passkeys_rp_id)))
    ) THEN
        RAISE EXCEPTION 'reviewed recovery account unavailable';
    END IF;

    DELETE FROM access_sessions;
    DELETE FROM access_oidc_flows;
    DELETE FROM step_up_grants;
    DELETE FROM webauthn_ceremonies;
    DELETE FROM access_previews;
    UPDATE enrollment_links SET superseded_at=now() WHERE used_at IS NULL AND superseded_at IS NULL;
    UPDATE local_users SET session_epoch=session_epoch+1,
        roles=CASE WHEN id=recovery THEN roles ELSE array_remove(roles,'admin') END;
    INSERT INTO access_principals(provider,instance,subject,display_name,kubernetes_username,observed_at,suspended)
        SELECT 'local','local',id,username,k8s_username,now(),true FROM local_users WHERE id<>recovery
        ON CONFLICT DO NOTHING;
    UPDATE access_principals SET suspended=true WHERE provider<>'local' OR subject<>recovery;
    DELETE FROM access_memberships;
    WITH changes AS (
        UPDATE access_grants SET revoked_at=now(),version=version+1 WHERE revoked_at IS NULL RETURNING id
    ) SELECT COALESCE(jsonb_agg(id ORDER BY id),'[]'::jsonb) INTO retired FROM changes;
    UPDATE pending_cluster_targets SET status='cancelled' WHERE status='pending';
    UPDATE access_enrollments SET encrypted_token=''::bytea, credential_revision=credential_revision+1,
        renew_at=now()-interval '2 seconds', expires_at=now()-interval '1 second';
    UPDATE access_state SET revision=watermark+1;
    WITH bumped AS (
        UPDATE access_targets SET desired_revision=watermark+1
            RETURNING target_id,generation,desired_revision
    ) INSERT INTO access_work(target_id,generation,revision) SELECT * FROM bumped;
    INSERT INTO access_changes(actor,request_id,preview_id,revision,committed_at,review)
        VALUES ('system:offline-recovery',gen_random_uuid(),receipt,watermark+1,now(),
          jsonb_build_object('ID',receipt,'Actor','system:offline-recovery','Revision',previous,
            'Change',jsonb_build_object('Reason','Restore quarantine. Retired all grants, memberships and sessions. Recovery administrator ID '||recovery,
                                       'Revoke',retired)));
END
$quarantine$;
