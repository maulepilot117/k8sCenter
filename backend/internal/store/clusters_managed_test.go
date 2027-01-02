package store

import (
	"errors"
	"testing"
)

func TestManagedLocalActivation(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, version := range []uint{74, 75, 74, 75} {
		must(m.Migrate(version))
	}
	registry := NewClusterStore(pool, "key")
	policy := NewAccessStore(pool)
	pin := [32]byte{1}
	must(registry.Create(ctx, ClusterRecord{ID: "remote", Name: "east", APIServerURL: "https://test.invalid", AuthType: "token", AuthData: []byte("private")}))
	if !errors.Is(registry.EnsureManagedLocal(ctx, "remote", pin), ErrClusterConflict) {
		t.Fatal("existing remote ID was taken")
	}
	before, err := registry.Get(ctx, "remote")
	must(err)
	if before.APIServerURL != "https://test.invalid" || before.IsLocal {
		t.Fatal("remote was overwritten")
	}
	must(policy.ConfigurePilot(ctx, false))
	_, err = registry.ReserveTarget(ctx, PendingTarget{ID: "west", Name: "west", CAData: []byte("test CA"), APIServerURL: "https://west.example"}, "admin", "key", []byte("digest"))
	must(err)
	if !errors.Is(registry.EnsureManagedLocal(ctx, "west", pin), ErrClusterConflict) {
		t.Fatal("reservation was taken")
	}
	// Two independent replicas race to activate different configuration.
	start := make(chan struct{})
	done := make(chan error, 2)
	for _, first := range []byte{1, 2} {
		go func() { <-start; done <- registry.EnsureManagedLocal(ctx, "hub", [32]byte{first}) }()
	}
	close(start)
	a, b := <-done, <-done
	if (a == nil) == (b == nil) {
		t.Fatalf("expected one winner: %v %v", a, b)
	}
	if registry.CheckManagedLocal(ctx, "hub", pin) != nil {
		pin = [32]byte{2}
	}
	must(registry.CheckManagedLocal(ctx, "hub", pin))
	hub, err := registry.Get(ctx, "hub")
	must(err)
	must(registry.EnsureManagedLocal(ctx, "hub", pin))
	after, err := registry.Get(ctx, "hub")
	must(err)
	if !after.IsLocal || !after.CreatedAt.Equal(hub.CreatedAt) || !after.UpdatedAt.Equal(hub.UpdatedAt) {
		t.Fatal("local registration changed on restart")
	}
	if registry.EnsureManagedLocal(ctx, "another", pin) == nil {
		t.Fatal("local id changed")
	}
	if policy.ConfigurePilot(ctx, false) == nil {
		t.Fatal("unsafe downgrade")
	}
	_, err = pool.Exec(ctx, "UPDATE access_state SET pilot_config_digest=NULL WHERE singleton AND pilot_enabled")
	must(err)
	if registry.CheckManagedLocal(ctx, "hub", pin) == nil {
		t.Fatal("cleared digest still ready")
	}
	must(registry.EnsureManagedLocal(ctx, "hub", [32]byte{3}))
	if registry.CheckManagedLocal(ctx, "hub", pin) == nil {
		t.Fatal("previous digest still ready")
	}
}
