package store

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestModelAccessMigrationConcurrentWriter(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(65); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, `
		INSERT INTO clusters(id,name,api_server_url,auth_data,is_local)
			VALUES ('local','local','in-cluster','opaque',true);
		INSERT INTO ai_connections(owner_id,shared,kind,endpoint)
			VALUES ('admin',true,'lm-studio','https://model.test')`); err != nil {
		_ = writer.Rollback(context.Background())
		t.Fatal(err)
	}

	// Commit only once the migration is waiting on this legacy writer.
	// With late locking, the governance backfill has already missed both
	// rows by the time the migration tries to create its foreign keys.
	waitAndCommit := func() error {
		defer func() {
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_ = writer.Rollback(cleanup)
		}()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-tick.C:
			}
			var blocked bool
			err := writer.QueryRow(ctx, `SELECT EXISTS (
				SELECT FROM pg_locks WHERE NOT granted AND locktype='relation'
				AND relation IN ('clusters'::regclass,'ai_connections'::regclass)
				AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&blocked)
			if err != nil {
				return err
			}
			if blocked {
				return writer.Commit(ctx)
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- waitAndCommit() }()
	migrationErr := m.Migrate(66)
	if migrationErr != nil {
		cancel()
	}
	if writerErr := <-done; writerErr != nil || migrationErr != nil {
		t.Fatalf("concurrent writer: %v, migration: %v", writerErr, migrationErr)
	}

	var registration, route, origin, tracked bool
	err = pool.QueryRow(t.Context(), `SELECT
		EXISTS (SELECT FROM ai_model_governance WHERE kind='registration' AND ref='local'),
		EXISTS (SELECT FROM ai_model_governance WHERE kind='route' AND ref=c.id::text),
		EXISTS (SELECT FROM ai_model_governance WHERE kind='origin' AND ref=ai_model_origin(c.endpoint)),
		EXISTS (SELECT FROM ai_model_origins WHERE route_id=c.id AND origin=ai_model_origin(c.endpoint))
		FROM ai_connections c WHERE c.endpoint='https://model.test'`).Scan(&registration, &route, &origin, &tracked)
	if err != nil || !registration || !route || !origin || !tracked {
		t.Fatalf("concurrent upgrade registration=%t route=%t origin=%t tracked=%t: %v", registration, route, origin, tracked, err)
	}
}

func TestModelAccessMigrationHistory(t *testing.T) {
	for _, tc := range []struct{ name, change string }{
		{"moved provider", `UPDATE ai_connections SET endpoint='https://new.example'`},
		{"moved provider with clone at old origin", `
			UPDATE ai_connections SET endpoint='https://new.example';
			INSERT INTO ai_connections(owner_id,shared,kind,endpoint) VALUES ('admin',true,'litellm','https://old.example')`},
		{"removed registration", `DELETE FROM clusters WHERE id='old'`},
		{"removed provider", `DELETE FROM ai_connections`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			m, pool := migrationScratchDB(t)
			url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
			if err := m.Migrate(65); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO clusters(id,name,api_server_url,auth_data) VALUES ('old','old','https://cluster.example','opaque');
				INSERT INTO ai_connections(owner_id,shared,kind,endpoint) VALUES ('admin',true,'litellm','https://old.example');
				INSERT INTO ai_budgets(id,route_id,starts_at,ends_at,calls,bytes,tokens)
					SELECT gen_random_uuid(),id::text,now()-interval '2 hours',now()-interval '1 hour',5,1024,100 FROM ai_connections`); err != nil {
				t.Fatal(err)
			}
			if err := m.Migrate(66); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, tc.change); err != nil {
				t.Fatal(err)
			}
			if err := RollbackAIModelAccessMigration(ctx, url); !isPgError(err, "P0001") {
				t.Fatalf("rollback could lose restrictions: %v", err)
			}
			if v, dirty, err := m.Version(); err != nil || dirty || v != 66 {
				t.Fatalf("version after refusal = %d dirty=%t: %v", v, dirty, err)
			}
		})
	}
}

func TestModelAccessMigration(t *testing.T) {
	for _, state := range []string{"fresh", "populated"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			m, pool := migrationScratchDB(t)
			url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
			if err := m.Migrate(65); err != nil {
				t.Fatal(err)
			}
			if state == "populated" {
				// The second registration never had a policy. The personal key was
				// revoked, leaving only the template's encrypted credential.
				_, err := pool.Exec(ctx, `
					INSERT INTO clusters(id,name,api_server_url,auth_data,is_local) VALUES
						('local','local','in-cluster','opaque',true),
						('missing','missing','https://cluster.test','opaque',false);
					INSERT INTO ai_policies(binding_id,generation,owner_id,revision)
						SELECT ai_binding_id,'local','admin',7 FROM clusters WHERE id='local';
					INSERT INTO ai_connections(owner_id,shared,kind,endpoint,allow_personal,revision)
						VALUES ('admin',true,'lm-studio','https://model.test',true,3);
					INSERT INTO ai_credentials(connection_id,connection_revision,key_version,ciphertext)
						SELECT id,revision,2,'encrypted-key' FROM ai_connections;
					INSERT INTO ai_export_grants(id,policy_id,generation,route_id,route_revision,ciphertext,key_version,expires_at)
						SELECT gen_random_uuid(),p.id,p.generation,c.id::text,c.revision,'encrypted-grant',2,now()-interval '1 day'
						FROM ai_policies p CROSS JOIN ai_connections c;
					INSERT INTO ai_connections(owner_id,shared,kind,endpoint,template_id,template_revision,revoked,revoked_by)
						SELECT 'user',false,kind,endpoint,id,revision,true,'user' FROM ai_connections;
					INSERT INTO ai_budgets(id,actor_id,starts_at,ends_at,calls,bytes,tokens)
						VALUES (gen_random_uuid(),'admin',now(),now()+interval '1 day',5,1024,100);
					INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,ciphertext,key_version)
						VALUES (gen_random_uuid(),'admin','interactive','completed',now(),'encrypted-input',2);
					INSERT INTO ai_consents(id,job_id,grant_id,policy_revision,purpose,strict,digest,scope_hash,stop_key,expires_at)
						SELECT gen_random_uuid(),j.id,g.id,7,'investigation',true,sha256(j.ciphertext),
							sha256(g.ciphertext),sha256(j.ciphertext || g.ciphertext),now()+interval '5 minutes'
						FROM ai_jobs j CROSS JOIN ai_export_grants g`)
				if err != nil {
					t.Fatal(err)
				}
			}

			// Compare all original fields including encrypted bytes, timestamps,
			// revisions, registration identities and consent hashes across both DDLs.
			legacy := func() string {
				t.Helper()
				var rows string
				err := pool.QueryRow(ctx, `SELECT jsonb_build_array(
					(SELECT jsonb_agg(c ORDER BY id) FROM clusters c),
					(SELECT jsonb_agg(p ORDER BY id) FROM ai_policies p),
					(SELECT jsonb_agg(g ORDER BY id) FROM ai_export_grants g),
					(SELECT jsonb_agg(c ORDER BY id) FROM ai_connections c),
					(SELECT jsonb_agg(k ORDER BY connection_id) FROM ai_credentials k),
					(SELECT jsonb_agg(b ORDER BY id) FROM ai_budgets b),
					(SELECT jsonb_agg(to_jsonb(c)-'access_id' ORDER BY id) FROM ai_consents c)
				)::text`).Scan(&rows)
				if err != nil {
					t.Fatal(err)
				}
				return rows
			}
			before := legacy()
			upgrade := func() {
				t.Helper()
				if err := m.Migrate(66); err != nil {
					t.Fatal(err)
				}
				if legacy() != before {
					t.Fatal("upgrade changed legacy records")
				}
				var unchanged bool
				err := pool.QueryRow(ctx, `SELECT
					NOT EXISTS (SELECT FROM ai_model_access) AND
					NOT EXISTS (SELECT FROM ai_model_defaults) AND
					NOT EXISTS (SELECT FROM ai_consents WHERE access_id IS NOT NULL) AND
					NOT EXISTS (SELECT FROM clusters c WHERE NOT EXISTS (
						SELECT FROM ai_model_governance WHERE kind='registration' AND ref=c.id)) AND
					NOT EXISTS (SELECT FROM ai_connections c WHERE NOT EXISTS (
						SELECT FROM ai_model_governance WHERE kind='route' AND ref=c.id::text))`).Scan(&unchanged)
				if err != nil || !unchanged {
					t.Fatalf("upgrade granted access or missed legacy governance: %v", err)
				}
				if state == "fresh" {
					var n int
					if err := pool.QueryRow(ctx, "SELECT count(*) FROM ai_model_governance").Scan(&n); err != nil || n != 0 {
						t.Fatalf("fresh governance markers = %d: %v", n, err)
					}
				}
			}
			upgrade()
			if err := RollbackAIModelAccessMigration(ctx, url); err != nil {
				t.Fatal(err)
			}
			var restored bool
			err := pool.QueryRow(ctx, `SELECT is_nullable='NO' AND
				to_regclass('ai_model_access') IS NULL AND to_regclass('ai_model_defaults') IS NULL AND
				to_regclass('ai_model_governance') IS NULL
				FROM information_schema.columns
				WHERE table_schema='public' AND table_name='ai_consents' AND column_name='grant_id'`).Scan(&restored)
			if err != nil || !restored {
				t.Fatalf("rollback left changes to the model access schema: %v", err)
			}
			if columnExists(t, pool, "ai_consents", "access_id") || legacy() != before {
				t.Fatal("rollback failed to restore legacy consents and data")
			}
			upgrade()
			if state == "fresh" {
				return
			}

			const insert = `INSERT INTO ai_consents(id,job_id,grant_id,access_id,policy_revision,purpose,strict,digest,scope_hash,stop_key,expires_at)
				SELECT gen_random_uuid(),job_id,$1,$2,policy_revision,$3,true,digest,scope_hash,stop_key,now()+interval '5 minutes'
				FROM ai_consents WHERE grant_id IS NOT NULL`
			access := uuid.NewString()
			for _, tc := range []struct {
				grant, access any
				purpose       string
			}{
				{nil, nil, "investigation"},
				{uuid.NewString(), access, "investigation"},
				{nil, access, "probe"},
				{nil, access, "monitor"},
			} {
				if _, err := pool.Exec(ctx, insert, tc.grant, tc.access, tc.purpose); !isPgError(err, "23514") {
					t.Fatalf("expected authority check violation for %+v: %v", tc, err)
				}
			}
			if tag, err := pool.Exec(ctx, insert, nil, access, "investigation"); err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("access-backed investigation: %v, %v", tag, err)
			}
			if err := RollbackAIModelAccessMigration(ctx, url); !isPgError(err, "P0001") {
				t.Fatalf("downgrade with access-backed consent: %v", err)
			}
			if v, dirty, err := m.Version(); err != nil || dirty || v != 66 {
				t.Fatalf("version after refusal = %d dirty=%t: %v", v, dirty, err)
			}
			var n int
			if err := pool.QueryRow(ctx, "SELECT count(*) FROM ai_consents WHERE access_id=$1", access).Scan(&n); err != nil || n != 1 {
				t.Fatalf("access-backed history after refusal = %d: %v", n, err)
			}
		})
	}
}
