package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestClusterNamesSharedAcrossPendingAndLegacy(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(70); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	s := NewClusterStore(pool, "encryption-key")
	create := func(name string) error {
		return s.Create(ctx, ClusterRecord{ID: "legacy-" + name, Name: name, APIServerURL: "https://example:6443", CAData: []byte("CA"), AuthType: "token", AuthData: []byte("initial")})
	}
	reserve := func(name string) error {
		_, err := s.ReserveTarget(ctx, PendingTarget{ID: "pending-" + name, Name: name, APIServerURL: "https://example:6443", CAData: []byte("CA")}, "admin", name, []byte(name))
		return err
	}
	if err := create("live"); err != nil {
		t.Fatal(err)
	}
	if err := reserve("live"); !errors.Is(err, ErrClusterNameTaken) {
		t.Fatalf("reserve after legacy: %v", err)
	}
	for _, name := range []string{"cancelled", "expired"} {
		if err := reserve(name); err != nil {
			t.Fatal(err)
		}
		if err := create(name); !errors.Is(err, ErrClusterNameTaken) {
			t.Fatalf("legacy after reservation: %v", err)
		}
		if name == "cancelled" {
			if err := s.CancelTarget(ctx, "pending-"+name); err != nil {
				t.Fatal(err)
			}
		} else if _, err := pool.Exec(ctx, `UPDATE pending_cluster_targets SET expires_at=now() WHERE name=$1`, name); err != nil {
			t.Fatal(err)
		}
		if err := create(name); err != nil {
			t.Fatalf("legacy after %s: %v", name, err)
		}
	}
	for i := range 8 {
		name := fmt.Sprintf("race-%d", i)
		start := make(chan struct{})
		results := make(chan error, 2)
		go func() { <-start; results <- create(name) }()
		go func() { <-start; results <- reserve(name) }()
		close(start)
		a, b := <-results, <-results
		if (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), ErrClusterNameTaken) {
			t.Fatalf("race %d: %v %v", i, a, b)
		}
	}
}

func TestClusterCredentialMigrationAndRotation(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(69); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	const key = "test-key-for-encryption"
	s := NewClusterStore(pool, key)
	// Seed the pre-pin schema with the old shape of a registration.
	ca, err := Encrypt([]byte("CA"), key)
	if err != nil {
		t.Fatal(err)
	}
	original, err := Encrypt([]byte("original"), key)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO clusters(id,name,api_server_url,ca_data,auth_data)
		VALUES ('legacy','legacy','https://example.org:6443',$1,$2)`, ca, original)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Migrate(70); err != nil {
		t.Fatal(err)
	}
	before, err := s.Get(ctx, "legacy")
	if err != nil || before.CredentialRevision != 1 || before.CredentialPin != (CredentialPin{}) {
		t.Fatalf("legacy backfill: %v", err)
	}
	if err = m.Migrate(69); err != nil {
		t.Fatal(err)
	}
	if err = m.Migrate(70); err != nil {
		t.Fatal(err)
	}
	pin := CredentialPin{Marker: "ns-uid", Username: "request", UID: "sa-uid"}
	if err = s.Create(ctx, ClusterRecord{ID: "fresh", Name: "fresh", APIServerURL: "https://fresh.example:6443", CAData: []byte("CA"), AuthType: "token", AuthData: []byte("initial"), CredentialPin: pin}); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.Get(ctx, "fresh")
	if err != nil || fresh.CredentialPin != pin || fresh.CredentialRevision != 1 {
		t.Fatalf("registration pin not persisted: %v", err)
	}
	if err = s.UpdateProbeStatus(ctx, before, "connected", "", "v1", 3); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- s.RotateCredential(ctx, before, "replacement", pin) }()
	}
	a, b := <-results, <-results
	if (a == nil) == (b == nil) || !errors.Is(errors.Join(a, b), ErrClusterConflict) {
		t.Fatalf("concurrent replacements: %v %v", a, b)
	}
	if err = s.UpdateProbeStatus(ctx, before, "connected", "", "stale", 1); err == nil {
		t.Fatal("late probe overwrote status")
	}
	after, err := s.Get(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if !after.CreatedAt.Equal(before.CreatedAt) || after.CredentialRevision != 2 || after.CredentialPin != pin || after.Status != "unknown" || after.LastProbedAt != nil {
		t.Fatal("lost rotation invariants")
	}
	token, err := Decrypt(after.AuthData, key)
	if err != nil || string(token) != "replacement" {
		t.Fatal("stored credential was not encrypted replacement")
	}
	pin.Marker = "different"
	if err = s.RotateCredential(ctx, after, "other", pin); !errors.Is(err, ErrClusterConflict) {
		t.Fatal("changed pin accepted")
	}
}

func TestPendingClusterLifecycle(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(70); err != nil {
		t.Fatal(err)
	}
	s := NewClusterStore(pool, "encryption-key")
	ctx := t.Context()
	b := PendingTarget{ID: "reserved", Name: "dev", APIServerURL: "https://example:6443", CAData: []byte("CA")}
	r, err := s.ReserveTarget(ctx, b, "admin", "key", []byte("digest"))
	if err != nil || r.Generation.IsZero() || !r.ExpiresAt.Equal(r.Generation.Add(15*time.Minute)) || r.CAData != nil {
		t.Fatalf("reserve: %v", err)
	}
	if _, err = s.Get(ctx, "reserved"); err == nil {
		t.Fatal("pending is routable")
	}
	if rows, err := s.List(ctx); err != nil || len(rows) > 0 {
		t.Fatal("pending in registry")
	}
	b.ID = "second"
	retry, err := s.ReserveTarget(ctx, b, "admin", "key", []byte("digest"))
	if err != nil || retry.ID != r.ID {
		t.Fatalf("idempotent retry: %v", err)
	}
	if _, err = s.ReserveTarget(ctx, b, "admin", "key", []byte("changed")); !errors.Is(err, ErrClusterConflict) {
		t.Fatal("key reuse accepted")
	}
	if err = s.CancelTarget(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	pin := CredentialPin{Marker: "ns-uid", Username: "request", UID: "sa-uid"}
	if err = s.PromoteTarget(ctx, r.ID, r.Generation, "token", pin); !errors.Is(err, ErrClusterConflict) {
		t.Fatal("promoted cancelled")
	}
	r, err = s.ReserveTarget(ctx, b, "admin", "key2", []byte("digest"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, "UPDATE pending_cluster_targets SET expires_at=now() WHERE id=$1", r.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.PromoteTarget(ctx, r.ID, r.Generation, "token", pin); !errors.Is(err, ErrClusterConflict) {
		t.Fatal("promoted expired")
	}
	b.ID = "third"
	r, err = s.ReserveTarget(ctx, b, "admin", "key3", []byte("digest"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.PromoteTarget(ctx, r.ID, r.Generation.Add(time.Second), "token", pin); !errors.Is(err, ErrClusterConflict) {
		t.Fatal("promoted stale generation")
	}
	if err = s.PromoteTarget(ctx, r.ID, r.Generation, "token", pin); err != nil {
		t.Fatal(err)
	}
	if err = s.PromoteTarget(ctx, r.ID, r.Generation, "token", pin); !errors.Is(err, ErrClusterConflict) {
		t.Fatal("double promotion")
	}
	c, err := s.Get(ctx, r.ID)
	if err != nil || !c.CreatedAt.Equal(r.Generation) || c.CredentialPin != pin {
		t.Fatalf("lost identity: %v", err)
	}
}
