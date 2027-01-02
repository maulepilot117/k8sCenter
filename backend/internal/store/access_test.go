package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func shadowFixture(t *testing.T) *AccessStore {
	t.Helper()
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(68); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(t.Context(), `INSERT INTO local_users(id,username,password_phc,k8s_username,k8s_groups,roles)
        SELECT id,id,'placeholder',id,ARRAY['system:authenticated'],ARRAY['admin'] FROM unnest(ARRAY['admin1','admin2']) AS id;
        INSERT INTO clusters(id,name,api_server_url,auth_data,is_local)
        VALUES ('hub','hub','in-cluster','opaque',true)`); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(69); err != nil {
		t.Fatal(err)
	}
	return NewAccessStore(pool)
}

func shadowView(t *testing.T, s *AccessStore) access.Snapshot {
	t.Helper()
	view, err := s.ShadowSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func shadowApply(t *testing.T, s *AccessStore, c access.Change) access.Review {
	t.Helper()
	r, err := s.PreviewShadow(t.Context(), "admin1", c)
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.CommitShadow(t.Context(), "admin1", r.ID, uuid.NewString())
	if err != nil || n != r.Revision+1 {
		t.Fatalf("commit %d after %d: %v", n, r.Revision, err)
	}
	return r
}

func TestShadowAccessMigration(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(69); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(68); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(69); err != nil {
		t.Fatal(err)
	}
	s := NewAccessStore(pool)
	if v := shadowView(t, s); v.Revision != 0 || len(v.Principals) != 0 || v.InstallationID == "" {
		t.Fatal(v)
	}
	at := time.Now().Add(-time.Minute)
	if _, err := s.ObserveIdentity(t.Context(), access.Identity{Provider: "ldap", Instance: "corp", Subject: "uid", ObservedAt: at, ExpiresAt: at.Add(10 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(68); err == nil {
		t.Fatal("downgraded over populated inventory")
	}
}

func TestShadowAccessFirstLoginAndMembership(t *testing.T) {
	s := shadowFixture(t)
	ctx := t.Context()
	target := access.Target{ID: "hub", Generation: "local", Marker: "m"}
	entry := access.Entry{TargetID: "hub", Generation: "local", Role: "reader", RoleUID: "r", RulesDigest: "digest", Namespace: "finance", NamespaceUID: "ns", BindingName: "reader-binding", BindingUID: "b", Approved: true}
	if err := s.StageShadowCatalog(ctx, "admin1", target, []access.Entry{entry}); err != nil {
		t.Fatal(err)
	}
	id := shadowView(t, s).Catalog[0].ID
	team := shadowApply(t, s, access.Change{Reason: "provision teams", CreateGroups: []access.Group{
		{Provider: "oidc", Instance: "corp", Name: "finance"}, {Provider: "local", Instance: "local", Name: "support"}}})
	external, local := team.Change.CreateGroups[0].ID, team.Change.CreateGroups[1].ID
	r := shadowApply(t, s, access.Change{Reason: "initial assignment", Add: []access.Grant{{GroupID: external, EntryID: id}}})
	if len(r.Effects) != 0 || len(r.Targets) != 1 {
		t.Fatal("group before first login", r)
	}
	at := time.Now().UTC().Add(-time.Minute)
	ident := access.Identity{Provider: "oidc", Instance: "corp", Subject: "abc", DisplayName: "Alice", KubernetesUsername: "alice@company", Groups: []string{"finance", "finance"}, ObservedAt: at, ExpiresAt: at.Add(15 * time.Minute)}
	alice, err := s.ObserveIdentity(ctx, ident)
	if err != nil {
		t.Fatal(err)
	}
	active := shadowView(t, s)
	if active.Principals[0].KubernetesUsername != "alice@company" {
		t.Fatal("missing observed Kubernetes mapping")
	}
	if got := access.ResolveShadow(active, alice.ID, time.Now()); len(got) != 1 || got[0].GroupID != external || active.Targets[0].Revision != active.Revision {
		t.Fatalf("expected provisioning on first login: %+v %v", active, got)
	}
	other := ident
	other.Instance = "other"
	distinct, err := s.ObserveIdentity(ctx, other)
	if err != nil || distinct.ID == alice.ID || len(access.ResolveShadow(shadowView(t, s), distinct.ID, time.Now())) != 0 {
		t.Fatalf("provider isolation: %+v %v", distinct, err)
	}
	shadowApply(t, s, access.Change{Reason: "direct and local", Add: []access.Grant{{GroupID: local, EntryID: id}, {PrincipalID: alice.ID, EntryID: id}},
		Members: []access.MemberEdit{{GroupID: local, PrincipalID: alice.ID, Add: true}}})
	if n := len(access.ResolveShadow(shadowView(t, s), alice.ID, time.Now())); n != 3 {
		t.Fatalf("got %d sources", n)
	}
	update := ident
	update.DisplayName = "Alex"
	update.KubernetesUsername = "alex@company"
	update.ObservedAt = at.Add(time.Second)
	update.Groups = nil
	renamed, err := s.ObserveIdentity(ctx, update)
	if err != nil || renamed.ID != alice.ID || renamed.DisplayName != "Alex" || renamed.KubernetesUsername != "alex@company" {
		t.Fatalf("renamed: %+v %v", renamed, err)
	}
	if _, err := s.ObserveIdentity(ctx, ident); !errors.Is(err, ErrAccessStale) {
		t.Errorf("late observation: %v", err)
	}
	if n := len(access.ResolveShadow(shadowView(t, s), alice.ID, time.Now())); n != 2 {
		t.Fatalf("got %d sources after external removal", n)
	}
	paused := shadowApply(t, s, access.Change{Reason: "pause", Suspend: []access.Suspension{{PrincipalID: alice.ID, Suspend: true}}})
	if len(paused.Effects) != 1 || len(paused.Effects[0].Before) != 2 || len(paused.Effects[0].After) != 0 {
		t.Fatal("pause diff", paused)
	}
	update.ObservedAt = at.Add(2 * time.Second)
	if p, err := s.ObserveIdentity(ctx, update); err != nil || !p.Suspended {
		t.Fatalf("new login must preserve suspension: %+v %v", p, err)
	}
	shadowApply(t, s, access.Change{Reason: "reviewed reactivation", Suspend: []access.Suspension{{PrincipalID: alice.ID}}})
	if _, err := s.pool.Exec(ctx, "DELETE FROM clusters WHERE id='hub'"); err != nil {
		t.Fatal(err)
	}
	gone := shadowView(t, s)
	if len(access.ResolveShadow(gone, alice.ID, time.Now())) != 0 || len(gone.Grants) != 3 {
		t.Fatal("orphaned target", gone)
	}
}

// Run both commits on independent workers, with a bounded test deadline.
func shadowRace(t *testing.T, s *AccessStore, first, second access.Review, key1, key2 string) []error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ch := make(chan error, 2)
	start := make(chan struct{})
	for _, pair := range [][2]string{{first.ID, key1}, {second.ID, key2}} {
		go func() { <-start; _, err := s.CommitShadow(ctx, "admin1", pair[0], pair[1]); ch <- err }()
	}
	close(start)
	return []error{<-ch, <-ch}
}

func TestShadowAccessCommitRace(t *testing.T) {
	s := shadowFixture(t)
	ctx := t.Context()
	var previews []access.Review
	for _, id := range []string{"admin1", "admin2"} {
		if _, err := s.ObserveIdentity(ctx, access.Identity{Provider: "local", Instance: "local", Subject: id}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range shadowView(t, s).Principals {
		r, err := s.PreviewShadow(ctx, "admin1", access.Change{Reason: "demotion rehearsal", Suspend: []access.Suspension{{PrincipalID: p.ID, Suspend: true}}})
		if err != nil {
			t.Fatal(err)
		}
		previews = append(previews, r)
	}
	if len(previews) != 2 {
		t.Fatal(previews)
	}
	errs := shadowRace(t, s, previews[0], previews[1], uuid.NewString(), uuid.NewString())
	if !(errs[0] == nil && errors.Is(errs[1], ErrAccessStale) || errs[1] == nil && errors.Is(errs[0], ErrAccessStale)) {
		t.Fatal(errs)
	}
	remaining := ""
	for _, p := range shadowView(t, s).Principals {
		if !p.Suspended {
			remaining = p.ID
		}
	}
	if _, err := s.PreviewShadow(ctx, "admin1", access.Change{Reason: "would strand installation", Suspend: []access.Suspension{{PrincipalID: remaining, Suspend: true}}}); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatalf("last admin: %v", err)
	}
	r, err := s.PreviewShadow(ctx, "admin1", access.Change{Reason: "retry", CreateGroups: []access.Group{{Provider: "local", Instance: "local", Name: "ops"}}})
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.NewString()
	if _, err := s.CommitShadow(ctx, "admin2", r.ID, key); !errors.Is(err, ErrAccessStale) {
		t.Fatalf("wrong actor: %v", err)
	}
	for _, err := range shadowRace(t, s, r, r, key, key) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CommitShadow(ctx, "admin1", previews[0].ID, key); !errors.Is(err, ErrAccessConflict) {
		t.Fatalf("same key, changed intent: %v", err)
	}
	var changes, live, active int
	if err := s.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM access_changes),
        (SELECT count(*) FROM local_users WHERE roles=ARRAY['admin'] AND k8s_groups=ARRAY['system:authenticated']),
        (SELECT count(*) FROM access_work WHERE state<>'shadow')`).Scan(&changes, &live, &active); err != nil || changes != 2 || live != 2 || active != 0 {
		t.Fatalf("history=%d live=%d active=%d err=%v", changes, live, active, err)
	}
}

func TestShadowAccessRejectsObsoleteReview(t *testing.T) {
	s := shadowFixture(t)
	ctx := t.Context()
	p, err := s.ObserveIdentity(ctx, access.Identity{Provider: "local", Instance: "local", Subject: "admin2"})
	if err != nil {
		t.Fatal(err)
	}
	var created time.Time
	if err := s.pool.QueryRow(ctx, `INSERT INTO clusters(id,name,api_server_url,auth_data)
        VALUES ('remote','remote','https://remote.example','opaque') RETURNING created_at`).Scan(&created); err != nil {
		t.Fatal(err)
	}
	target := access.Target{ID: "remote", Generation: created.UTC().Format(time.RFC3339Nano), Marker: "marker"}
	entry := access.Entry{TargetID: target.ID, Generation: target.Generation, Role: "reader", RoleUID: "r",
		RulesDigest: "digest", BindingName: "reader-binding", BindingUID: "b", Approved: true}
	if err := s.StageShadowCatalog(ctx, "admin1", target, []access.Entry{entry}); err != nil {
		t.Fatal(err)
	}
	c := access.Change{Reason: "review", Add: []access.Grant{{PrincipalID: p.ID, EntryID: shadowView(t, s).Catalog[0].ID}}}
	for _, tc := range []struct{ label, sql string }{
		{"expired", "UPDATE access_previews SET expires_at=now()-interval '1 minute'"},
		{"replaced", "UPDATE clusters SET created_at=created_at+interval '1 day' WHERE id='remote'"},
	} {
		r, err := s.PreviewShadow(ctx, "admin1", c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.pool.Exec(ctx, tc.sql); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CommitShadow(ctx, "admin1", r.ID, uuid.NewString()); !errors.Is(err, ErrAccessStale) {
			t.Fatalf("%s: %v", tc.label, err)
		}
	}
	if v := shadowView(t, s); len(v.Grants) != 0 || v.Targets[0].Current {
		t.Fatal("an obsolete review changed proposed access")
	}
	if _, err := s.PreviewShadow(ctx, "admin1", c); !errors.Is(err, access.ErrInvalidChange) {
		t.Fatalf("accepted new grant for a stale registration: %v", err)
	}
}
