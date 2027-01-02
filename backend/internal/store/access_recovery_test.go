package store

import (
	"os"
	"testing"
)

// Simulate a stale restored database containing a still-valid grant, a session,
// an already revoked grant, a live request token and an unobserved local admin.
func TestAccessRecovery(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	// The operator procedure requires exclusive access to the restored copy.
	if src, dst := m.Close(); src != nil || dst != nil {
		t.Fatalf("close migrator: %v, %v", src, dst)
	}
	ctx := t.Context()
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	exec := func(sql string) {
		t.Helper()
		if _, err := c.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`
 UPDATE access_state SET pilot_enabled=true, revision=5;
 INSERT INTO local_users(id,username,password_phc,k8s_username,roles)
 SELECT i,i,'test',i,ARRAY['admin'] FROM unnest(ARRAY['reviewed','other']) i;
 INSERT INTO access_principals(provider,instance,subject,display_name,kubernetes_username,observed_at)
 VALUES ('local','local','reviewed','reviewed','reviewed',now());
 INSERT INTO access_targets VALUES ('hub','local','marker','managed',5);
 INSERT INTO access_catalog VALUES(gen_random_uuid(),'hub','local','team','ns','reader','role','digest','read','binding',true);
 INSERT INTO access_grants(id,principal_id,entry_id,starts_at,revoked_at,version,actor,reason)
 SELECT gen_random_uuid(),p.id,c.id,now()-interval '1 hour',ts,1,'reviewed','test'
 FROM access_principals p CROSS JOIN access_catalog c CROSS JOIN unnest(ARRAY[NULL,now()]) ts;
 INSERT INTO access_sessions(family,principal_id,user_id,provider) SELECT 's',id,subject,provider FROM access_principals;
 INSERT INTO access_refresh VALUES (decode('01','hex'),'s',false);
 INSERT INTO access_enrollments VALUES ('hub','local','https://test','catalog','guard','user','uid','opaque',1,
    now()+interval '1 hour',now()+interval '10 minutes');
 SELECT set_config('kc.installation',installation_id::text,false) FROM access_state;
 SET kc.watermark='4'; SET kc.admin='reviewed'; SET kc.confirm='quarantine-restored-copy';
 `)
	script, err := os.ReadFile("../../../scripts/quarantine-restored-access.sql")
	if err != nil {
		t.Fatal(err)
	}
	reject := func() {
		t.Helper()
		if _, err := c.Exec(ctx, string(script)); err == nil {
			t.Fatal("unsafe quarantine accepted")
		}
	}
	reject()
	exec("SET kc.watermark='17'; SET kc.admin='other'")
	reject()
	exec("SET kc.admin='reviewed'")
	exec(string(script))
	reject()
	var ok bool
	err = c.QueryRow(ctx, `SELECT
 (SELECT pilot_enabled AND revision=18 FROM access_state)
 AND (SELECT count(*)=2 AND bool_and(revoked_at IS NOT NULL) AND sum(version)=3 FROM access_grants)
 AND (SELECT count(*)=1 FROM access_work WHERE revision=18 AND state='shadow')
 AND NOT EXISTS(SELECT FROM access_refresh) AND NOT EXISTS(SELECT FROM access_sessions)
 AND (SELECT suspended FROM access_principals WHERE subject='other')
 AND (SELECT NOT ('admin'=ANY(roles)) FROM local_users WHERE id='other')
 AND (SELECT NOT suspended FROM access_principals WHERE subject='reviewed')
 AND (SELECT expires_at<now() AND octet_length(encrypted_token)=0 FROM access_enrollments)
 AND (SELECT jsonb_array_length(review->'Change'->'Revoke')=1 FROM access_changes WHERE revision=18)`).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("quarantine failed: %v", err)
	}
	script, err = os.ReadFile("../../../scripts/repin-managed-access.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE access_state SET pilot_config_digest=decode(repeat('bb',32),'hex');
	INSERT INTO access_grants(id,principal_id,entry_id,starts_at,version,actor,reason)
	SELECT gen_random_uuid(),p.id,c.id,now(),1,'reviewed','fresh' FROM access_principals p
	CROSS JOIN access_catalog c WHERE p.subject='reviewed';
	INSERT INTO access_sessions(family,principal_id,user_id,provider)
	SELECT 'new',id,subject,provider FROM access_principals WHERE subject='reviewed';
	INSERT INTO access_refresh VALUES (decode('02','hex'),'new',false);
	SET kc.confirm='repin-stopped-hub'; SET kc.previous_digest='incorrect';`)
	reject()
	exec("SELECT set_config('kc.previous_digest',repeat('bb',32),false)")
	exec(string(script))
	reject()
	err = c.QueryRow(ctx, `SELECT pilot_enabled AND pilot_config_digest IS NULL
	    AND revision=19 AND (SELECT count(*)=1 AND bool_and(reason='fresh') FROM access_grants WHERE revoked_at IS NULL)
	    AND NOT EXISTS(SELECT FROM access_sessions) AND NOT EXISTS(SELECT FROM access_refresh)
	    AND EXISTS(SELECT FROM access_work WHERE revision=19 AND state='shadow') FROM access_state`).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("repin failed: %v", err)
	}
}
