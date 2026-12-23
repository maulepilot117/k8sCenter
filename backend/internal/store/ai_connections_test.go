package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIConnectionMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	ctx := t.Context()
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := m.Migrate(46); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_audit_events(attempt_id,operation_id,actor_id,action,phase)
        VALUES(gen_random_uuid(),gen_random_uuid(),'admin','policy.replace','attempt')`); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	s := NewAIStore(&DB{Pool: pool}, "", testAIKey)
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "custom", Endpoint: "https://example.org"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		db, err := New(ctx, url, 0, 0, testLogger())
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
		if got, err := s.Connection(ctx, "admin", c.ID, 1); err != nil || got != c {
			t.Fatalf("lost connection: %v %v", got, err)
		}
	}
	// Startup migrates to head. Restore version 47 for its rollback guard.
	if err := m.Migrate(47); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		t.Fatal(err)
	}
	for _, stmt := range []string{"UPDATE ai_connections SET revision=0", "UPDATE ai_connections SET kind='unknown'", "UPDATE ai_connections SET shared=false"} {
		if _, err := pool.Exec(ctx, stmt); !isPgError(err, "23514") {
			t.Fatalf("missing constraint for %s: %v", stmt, err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_models(connection_id,connection_revision,model) VALUES ($1,2,'m')`, c.ID); !isPgError(err, "23503") {
		t.Fatalf("model accepted wrong revision: %v", err)
	}
	if err := RollbackAIConnectionsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("guard: %v", err)
	}
	if v, dirty, err := m.Version(); v != 47 || dirty || err != nil {
		t.Fatalf("after refusal: %d %t %v", v, dirty, err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM ai_connections WHERE id=$1", c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_audit_events(attempt_id,operation_id,actor_id,action,phase)
        VALUES(gen_random_uuid(),gen_random_uuid(),'admin','connection.create','attempt')`); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIConnectionsMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatalf("audit guard: %v", err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM ai_audit_events WHERE action='connection.create'"); err != nil {
		t.Fatal(err)
	}
	if err := RollbackAIConnectionsMigration(ctx, url); err != nil {
		t.Fatal(err)
	}
	var retained bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('ai_connections') IS NULL AND to_regclass('ai_audit_events') IS NOT NULL`).Scan(&retained); err != nil || !retained {
		t.Fatalf("downgrade: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM ai_audit_events WHERE action='policy.replace')").Scan(&retained); err != nil || !retained {
		t.Fatalf("lost previous audit history: %v", err)
	}
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
}

func TestAIConnectionOwnership(t *testing.T) {
	ctx := t.Context()
	pool := testDB(t)
	s := NewAIStore(&DB{Pool: pool}, "", testAIKey)
	a, b := testOwnerID(t), testOwnerID(t)
	req := contract.Connection{OperationID: uuid.NewString(), Shared: true, Kind: "custom", Endpoint: "https://example.org", TrustRef: "ca1", AllowPersonal: true}
	secret := []byte("distinctive-fake-credential")
	parent, err := s.SaveConnection(ctx, a, req, secret)
	if err != nil || parent.OwnerID != a || !parent.HasCredential || parent.Revision != 1 {
		t.Fatalf("create: %+v %v", parent, err)
	}
	if got, err := s.SaveConnection(ctx, a, req, secret); err != nil || got != parent {
		t.Fatalf("retry: %+v %v", got, err)
	}
	if _, err := s.SaveConnection(ctx, a, req, []byte("changed")); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("changed retry: %v", err)
	}
	personal := contract.Connection{TemplateID: parent.ID, TemplateRev: 1}
	if _, err := s.SaveConnection(ctx, b, personal, nil); !errors.Is(err, contract.ErrInvalidConnection) {
		t.Fatalf("empty personal credential: %v", err)
	}
	spoof := personal
	spoof.Endpoint = "https://other.example.org"
	if _, err := s.SaveConnection(ctx, b, spoof, secret); !errors.Is(err, contract.ErrInvalidConnection) {
		t.Fatalf("personal endpoint: %v", err)
	}
	child, err := s.SaveConnection(ctx, b, personal, secret)
	if err != nil || child.OwnerID != b || child.Endpoint != parent.Endpoint || child.TrustRef != parent.TrustRef || child.Kind != parent.Kind {
		t.Fatalf("personal: %+v %v", child, err)
	}
	if got, err := s.Connections(ctx, b, false); err != nil || len(got) != 1 || got[0] != child {
		t.Fatalf("personal list: %+v %v", got, err)
	}
	if got, err := s.Connections(ctx, a, false); err != nil || len(got) != 0 {
		t.Fatalf("foreign list: %+v %v", got, err)
	}
	if _, err := s.Connection(ctx, a, child.ID, 1); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatalf("foreign route: %v", err)
	}
	if _, err := s.ConnectionCredential(ctx, a, child); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatalf("foreign key: %v", err)
	}
	mismatch := child
	mismatch.Endpoint = "https://changed.example.org"
	if got, err := s.ConnectionCredential(ctx, b, mismatch); !errors.Is(err, contract.ErrConflict) || got != nil {
		t.Fatalf("accepted changed expected destination: %v", err)
	}
	personal.ID, personal.Revision = child.ID, 1
	if _, err := s.SaveConnection(ctx, b, personal, nil); !errors.Is(err, contract.ErrInvalidConnection) {
		t.Fatalf("empty personal update: %v", err)
	}
	if _, err := s.SaveConnection(ctx, a, personal, secret); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatalf("foreign update: %v", err)
	}
	if err := s.RevokeConnection(ctx, a, false, child.ID, 1); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatalf("foreign revoke: %v", err)
	}
	if got, err := s.ConnectionCredential(ctx, b, child); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("read key: %v", err)
	}
	// A failed update must roll back invalidation of every dependent.
	bad := parent
	bad.Kind = "unknown"
	if _, err := s.SaveConnection(ctx, a, bad, nil); !errors.Is(err, contract.ErrInvalidConnection) {
		t.Fatalf("invalid provider: %v", err)
	}
	if got, err := s.ConnectionCredential(ctx, b, child); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("failed update invalidated dependent: %v", err)
	}
	var sealed []byte
	if err := pool.QueryRow(ctx, "SELECT ciphertext FROM ai_credentials WHERE connection_id=$1", parent.ID).Scan(&sealed); err != nil || bytes.Contains(sealed, secret) {
		t.Fatalf("sealed key: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_credentials SET ciphertext=$1 WHERE connection_id=$2", sealed, child.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConnectionCredential(ctx, b, child); err == nil {
		t.Fatal("accepted swapped ciphertext")
	}
	if _, err := pool.Exec(ctx, "UPDATE ai_connections SET endpoint='https://other.example.org' WHERE id=$1", parent.ID); err != nil {
		t.Fatal(err)
	}
	drifted, err := s.Connection(ctx, a, parent.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConnectionCredential(ctx, a, drifted); err == nil {
		t.Fatal("accepted changed destination")
	}
	if _, err := s.Connection(ctx, b, child.ID, 1); err == nil {
		t.Fatal("accepted drift from parent")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_models(connection_id,connection_revision,model)
        VALUES($1,1,'test'),($2,1,'test')`, parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	parent.Endpoint = "https://updated.example.org"
	parent.OperationID = uuid.NewString()
	next, err := s.SaveConnection(ctx, b, parent, nil)
	if err != nil || next.OwnerID != a || next.HasCredential || next.Revision != 2 {
		t.Fatalf("shared update: %+v %v", next, err)
	}
	if got, err := s.SaveConnection(ctx, b, parent, nil); err != nil || got != next {
		t.Fatalf("update replay: %+v %v", got, err)
	}
	if got, err := s.ConnectionCredential(ctx, a, next); err != nil || got != nil {
		t.Fatalf("shared credential not cleared: %v", err)
	}
	if _, err := s.SaveConnection(ctx, a, parent, nil); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	if _, err := s.SaveConnection(ctx, a, req, secret); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale replay: %v", err)
	}
	if _, err := s.Connection(ctx, b, child.ID, 1); err == nil {
		t.Fatal("stale child")
	}
	var cleared bool
	if err := pool.QueryRow(ctx, `SELECT revoked AND revision=2 AND
        NOT EXISTS (SELECT FROM ai_credentials WHERE connection_id IN ($1,$2)) AND
        NOT EXISTS (SELECT FROM ai_models WHERE connection_id IN ($1,$2))
        FROM ai_connections WHERE id=$1`, child.ID, parent.ID).Scan(&cleared); err != nil || !cleared {
		t.Fatalf("dependent invalidation: %v", err)
	}
	personal = contract.Connection{TemplateID: parent.ID, TemplateRev: 2}
	active, err := s.SaveConnection(ctx, b, personal, secret)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.RevokeConnection(ctx, b, true, parent.ID, 2); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ConnectionCredential(ctx, b, active); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatalf("child survived parent revocation: %v", err)
	}
	if err := s.RevokeConnection(ctx, a, true, parent.ID, 2); err == nil {
		t.Fatal("different actor replay")
	}
}

func TestAIConnectionRotation(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ring")
	replaceAIRing(t, path, ringOne)
	s, err := NewAIStoreWithKeyFile(&DB{Pool: pool}, "", path)
	if err != nil {
		t.Fatal(err)
	}
	req := contract.Connection{Shared: true, Kind: "custom", Endpoint: "https://example.org"}
	secret := []byte("test")
	c, err := s.SaveConnection(ctx, "admin", req, secret)
	if err != nil {
		t.Fatal(err)
	}
	replaceAIRing(t, path, ringBoth)
	if n, err := s.RewrapCredentials(ctx, 1); err != nil || n != 1 {
		t.Fatalf("rewrap: %d %v", n, err)
	}
	replaceAIRing(t, path, ringTwo)
	if got, err := s.ConnectionCredential(ctx, "admin", c); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("after rotation: %v", err)
	}
	replaceAIRing(t, path, ringOne)
	if _, err := s.SaveConnection(ctx, "admin", req, secret); err == nil {
		t.Fatal("stale key accepted")
	}
}

func TestAIConnectionConcurrent(t *testing.T) {
	ctx := t.Context()
	s := NewAIStore(&DB{Pool: testDB(t)}, "", testAIKey)
	actor := testOwnerID(t)
	req := contract.Connection{OperationID: uuid.NewString(), Shared: true, Kind: "custom", Endpoint: "https://example.org"}
	type result struct {
		c   contract.Connection
		err error
	}
	results := make(chan result, 2)
	save := func(in contract.Connection) {
		c, err := s.SaveConnection(ctx, actor, in, nil)
		results <- result{c, err}
	}
	go save(req)
	go save(req)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.c != b.c {
		t.Fatalf("duplicate create: %+v %+v", a, b)
	}
	go save(a.c)
	go save(b.c)
	a, b = <-results, <-results
	if a.err != nil {
		a, b = b, a
	}
	if a.err != nil || a.c.Revision != 2 || !errors.Is(b.err, contract.ErrConflict) {
		t.Fatalf("competing updates: %+v %+v", a, b)
	}
	if err := s.RevokeConnection(ctx, actor, true, a.c.ID, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveConnection(ctx, actor, req, nil); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("retry after revoke: %v", err)
	}
}

func TestAIConnectionLimits(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	s := NewAIStore(&DB{Pool: pool}, "", testAIKey)
	req := contract.Connection{Shared: true, Kind: "custom", Endpoint: "https://example.org"}
	hidden, err := s.SaveConnection(ctx, "admin", req, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("secret")
	personal := contract.Connection{TemplateID: hidden.ID, TemplateRev: 2}
	if _, err := s.SaveConnection(ctx, "alice", personal, key); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Errorf("hidden template exposed by revision: %v", err)
	}
	req.AllowPersonal = true
	template, err := s.SaveConnection(ctx, "admin", req, nil)
	if err != nil {
		t.Fatal(err)
	}
	personal.TemplateID = template.ID
	if _, err := s.SaveConnection(ctx, "alice", personal, key); !errors.Is(err, contract.ErrConflict) {
		t.Errorf("visible stale template: %v", err)
	}
	personal.TemplateRev = 1
	wrongScope := personal
	wrongScope.ID, wrongScope.Revision = hidden.ID, 2
	if _, err := s.SaveConnection(ctx, "alice", wrongScope, key); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatalf("exposed shared update target: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_connections(owner_id,kind,endpoint,shared)
        SELECT 'admin','custom','https://example.org',true FROM generate_series(1,126)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveConnection(ctx, "other-admin", req, nil); !errors.Is(err, contract.ErrConnectionLimit) {
		t.Errorf("shared cap: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_connections(owner_id,kind,endpoint,shared,template_id,template_revision)
        SELECT 'alice','custom','https://example.org',false,$1,1 FROM generate_series(1,127)`, template.ID); err != nil {
		t.Fatal(err)
	}
	personal.OperationID = uuid.NewString()
	last, err := s.SaveConnection(ctx, "alice", personal, key)
	if err != nil {
		t.Fatal(err)
	}
	if retry, err := s.SaveConnection(ctx, "alice", personal, key); err != nil || retry != last {
		t.Fatalf("retry at cap: %v", err)
	}
	personal.OperationID = ""
	if _, err := s.SaveConnection(ctx, "alice", personal, key); !errors.Is(err, contract.ErrConnectionLimit) {
		t.Errorf("personal cap: %v", err)
	}
	if _, err := s.SaveConnection(ctx, "bob", personal, key); err != nil {
		t.Errorf("unrelated owner: %v", err)
	}
	if err := s.RevokeConnection(ctx, "alice", false, last.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveConnection(ctx, "alice", personal, key); err != nil {
		t.Errorf("slot not freed: %v", err)
	}
}
