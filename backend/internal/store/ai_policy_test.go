package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func grantTestRoute(t *testing.T, db *AIStore) string {
	t.Helper()
	c, err := db.SaveConnection(t.Context(), "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.RevokeConnection(context.Background(), "admin", true, c.ID, c.Revision); err != nil {
			t.Error(err)
		}
	})
	return c.ID
}

func TestAIGrantGeneration(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	owner := testOwnerID(t)
	cluster := uuid.NewString()
	create := func() {
		_, err := pool.Exec(ctx, `INSERT INTO clusters(id,name,api_server_url,auth_data,created_at) VALUES ($1,$1,'https://cluster.invalid','{}','2026-01-01 00:00:00+00')`, cluster)
		if err != nil {
			t.Fatal(err)
		}
	}
	create()
	db := NewAIStore(&DB{Pool: pool}, "local", "test-key-that-is-long-enough-for-ai")
	before, err := db.Policies(ctx, cluster)
	if err != nil || before.Generation != "2026-01-01T00:00:00Z" || before.BindingID == "" || len(before.Grants) != 0 || before.Revision != 0 {
		t.Fatalf("new registration: %+v, %v", before, err)
	}
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: grantTestRoute(t, db), RouteRev: 1, Rules: []contract.Policy{{Effect: "allow", ExpiresAt: time.Now().UTC().Add(time.Hour)}}}
	before.Grants = []contract.ExportGrant{grant}
	if err := db.PutPolicies(ctx, owner, before); err != nil {
		t.Fatal(err)
	}
	saved, err := db.Policies(ctx, cluster)
	if err != nil || saved.Revision != 1 || len(saved.Grants) != 1 || saved.Grants[0].ID != grant.ID || saved.Grants[0].Rules[0].Effect != "allow" {
		t.Fatalf("grant: %+v, %v", saved, err)
	}
	if err := db.PutPolicies(ctx, owner, before); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale create: %v", err)
	}
	wrongKey := NewAIStore(&DB{Pool: pool}, "local", "wrong-key-that-cannot-decrypt-policies")
	if _, err := wrongKey.Policies(ctx, cluster); err == nil {
		t.Fatal("read grants with a different key")
	}
	// An alternative grant must not bypass restrictions for the same route revision.
	duplicate := grant
	duplicate.ID = uuid.NewString()
	invalid := saved
	invalid.Grants = []contract.ExportGrant{grant, duplicate}
	if err := db.PutPolicies(ctx, owner, invalid); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("duplicate destination: %v", err)
	}
	after, err := db.Policies(ctx, cluster)
	if err != nil || after.Revision != 1 || len(after.Grants) != 1 || after.Grants[0].ID != grant.ID {
		t.Fatalf("failed replacement damaged grants: %+v, %v", after, err)
	}
	// Two pools, same revision. Exactly one writer may replace the grants.
	other := NewAIStore(&DB{Pool: testDB(t)}, "local", "test-key-that-is-long-enough-for-ai")
	errs := make(chan error, 2)
	for _, s := range []*AIStore{db, other} {
		go func() { errs <- s.PutPolicies(ctx, owner, saved) }()
	}
	a, b := <-errs, <-errs
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, contract.ErrConflict) {
		t.Fatalf("concurrent updates: %v, %v", a, b)
	}
	newVersion := saved
	newVersion.Revision = 2
	duplicate.RouteRev = 2
	newVersion.Grants = []contract.ExportGrant{grant, duplicate}
	if err := db.PutPolicies(ctx, owner, newVersion); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("preapproved future route revision: %v", err)
	}
	newVersion.Grants[1].RouteID = uuid.NewString()
	newVersion.Grants[1].RouteRev = 1
	if err := db.PutPolicies(ctx, owner, newVersion); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("preapproved missing route: %v", err)
	}
	newVersion.Grants[1].RouteID = grantTestRoute(t, db)
	if err := db.PutPolicies(ctx, owner, newVersion); err != nil {
		t.Fatalf("current routes: %v", err)
	}
	// Even reusing both the cluster ID and timestamp must not revive a grant.
	if err := NewClusterStore(pool, "").Delete(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	create()
	fresh, err := db.Policies(ctx, cluster)
	if err != nil || fresh.Generation != before.Generation || fresh.BindingID == before.BindingID || len(fresh.Grants) != 0 || fresh.Revision != 0 {
		t.Fatalf("reregister: %+v, %v", fresh, err)
	}
	if err := db.PutPolicies(ctx, owner, before); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("old binding accepted: %v", err)
	}
}

func TestAIPolicyOperationReplay(t *testing.T) {
	ctx := t.Context()
	pool := testDB(t)
	cluster, owner := uuid.NewString(), testOwnerID(t)
	if err := NewClusterStore(pool, "").EnsureLocal(ctx, cluster, "in-cluster"); err != nil {
		t.Fatal(err)
	}
	db := NewAIStore(&DB{Pool: pool}, cluster, "test-key-that-is-long-enough-for-ai")
	other := NewAIStore(&DB{Pool: testDB(t)}, cluster, "test-key-that-is-long-enough-for-ai")
	p, err := db.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"operationId":"`+uuid.NewString()+`"}`), &p); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().In(time.FixedZone("test", 19800)).Add(time.Hour).Truncate(time.Second)
	p.Grants = []contract.ExportGrant{{
		ID: uuid.NewString(), RouteID: grantTestRoute(t, db), RouteRev: 1,
		Assignments: []contract.Assignment{
			{ID: uuid.NewString(), Model: "small", AgentID: "triage", AgentRev: 2},
			{ID: uuid.NewString(), Model: "large", AgentID: "deploy", AgentRev: 1,
				Rules: []contract.Policy{{Effect: "deny", Groups: []string{"ops"}, ExpiresAt: expires.Add(-time.Minute)}}},
		},
		Rules: []contract.Policy{{Effect: "allow", ExpiresAt: expires}, {Effect: "deny", ActorIDs: []string{"bob"}}},
	}}
	// Competing requests for one operation both succeed and commit only once.
	errs := make(chan error, 2)
	for _, s := range []*AIStore{db, other} {
		go func() { errs <- s.PutPolicies(ctx, owner, p) }()
	}
	if a, b := <-errs, <-errs; a != nil || b != nil {
		t.Fatalf("identical concurrent retries: %v, %v", a, b)
	}
	var storedExpiry time.Time
	if err := pool.QueryRow(ctx, "SELECT expires_at FROM ai_export_grants WHERE id=$1", p.Grants[0].ID).Scan(&storedExpiry); err != nil || !storedExpiry.Equal(expires) {
		t.Fatalf("scoped deny changed grant expiry: got %v want %v, %v", storedExpiry, expires, err)
	}
	first, err := db.Policies(ctx, "local")
	if err != nil || first.Revision != 1 || len(first.Grants) != 1 {
		t.Fatalf("first revision: %+v, %v", first, err)
	}
	if stored := first.Grants[0].Rules[0].ExpiresAt; stored.Location() != time.UTC || !stored.Equal(expires) {
		t.Errorf("grant expiry not stored in UTC: %v", stored)
	}
	assignments := first.Grants[0].Assignments
	if len(assignments) != 2 || assignments[0].ID != p.Grants[0].Assignments[0].ID || assignments[1].Model != "large" ||
		len(assignments[1].Rules) != 1 || !assignments[1].Rules[0].ExpiresAt.Equal(expires.Add(-time.Minute)) {
		t.Fatalf("lost shared route assignments: %+v", assignments)
	}
	assignments[1].Model = "other"
	retry := p
	retry.Grants = first.Grants
	if err := other.PutPolicies(ctx, owner, retry); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("assignment change replayed as original operation: %v", err)
	}
	p.Grants[0].Rules[0].ExpiresAt = expires.UTC()
	if err := other.PutPolicies(ctx, owner, p); err != nil {
		t.Fatalf("same expiry sent in UTC did not replay: %v", err)
	}
	if err := db.PutPolicies(ctx, "another-admin", p); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("cross-actor replay: %v", err)
	}
	changed := p
	changed.Grants = []contract.ExportGrant{}
	if err := db.PutPolicies(ctx, owner, changed); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("changed grants: %v", err)
	}
	changed.Revision = 1
	if err := db.PutPolicies(ctx, owner, changed); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("reused operation at current revision: %v", err)
	}
	first.Grants = []contract.ExportGrant{}
	if err := db.PutPolicies(ctx, owner, first); err != nil {
		t.Fatal(err)
	}
	if err := other.PutPolicies(ctx, owner, p); err != nil {
		t.Fatalf("lost response retry after revocation: %v", err)
	}
	latest, err := db.Policies(ctx, "local")
	if err != nil || latest.Revision != 2 || len(latest.Grants) != 0 {
		t.Fatalf("retry overwrote revocation: %+v, %v", latest, err)
	}
}
