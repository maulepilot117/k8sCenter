package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/access"
)

func TestObserveIdentityOnlyEnqueuesChangedTargets(t *testing.T) {
	ctx := t.Context()
	s := shadowFixture(t)
	if _, err := s.pool.Exec(ctx, `INSERT INTO clusters(id,name,api_server_url,auth_data,is_local,created_at)
 VALUES ('other','remote','https://other','opaque',false,'2025-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	for _, target := range []access.Target{{ID: "hub", Generation: "local", Marker: "first"}, {ID: "other", Generation: "2025-01-01T00:00:00Z", Marker: "second"}} {
		e := access.Entry{TargetID: target.ID, Generation: target.Generation, Role: "reader", RoleUID: "r", RulesDigest: "digest", Namespace: "dev", NamespaceUID: "ns", BindingName: "b", BindingUID: "binding", Approved: true}
		if err := s.StageShadowCatalog(ctx, "admin1", target, []access.Entry{e}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Add(-time.Minute)
	id := access.Identity{Provider: "ldap", Instance: "corp", Subject: "alice", Groups: []string{"ops"}, ObservedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	p, err := s.ObserveIdentity(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	local := access.Identity{Provider: "local", Instance: "local", Subject: "admin2"}
	l, err := s.ObserveIdentity(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	v := shadowView(t, s)
	change := access.Change{Reason: "both targets"}
	for _, e := range v.Catalog {
		if e.TargetID == "hub" {
			change.Add = append(change.Add, access.Grant{GroupID: v.Groups[0].ID, EntryID: e.ID}, access.Grant{PrincipalID: l.ID, EntryID: e.ID})
		} else {
			change.Add = append(change.Add, access.Grant{PrincipalID: p.ID, EntryID: e.ID})
		}
	}
	shadowApply(t, s, change)
	revision := func() [2]int64 { v := shadowView(t, s); return [2]int64{v.Targets[0].Revision, v.Targets[1].Revision} }
	initial := revision()
	if _, err := s.ObserveIdentity(ctx, local); err != nil {
		t.Fatal(err)
	}
	refresh := func() {
		id.ObservedAt = id.ObservedAt.Add(time.Second)
		id.ExpiresAt = id.ExpiresAt.Add(time.Second)
		if _, err := s.ObserveIdentity(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	id.Groups = []string{"unused", "ops", "ops"}
	refresh()
	if got := revision(); got != initial {
		t.Fatalf("unchanged observation bumped targets %v -> %v", initial, got)
	}
	id.Groups = nil
	refresh()
	removed := revision()
	if removed[0] == initial[0] || removed[1] != initial[1] {
		t.Fatalf("unexpected revision after group removal %v -> %v", initial, removed)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE access_principals SET expires_at=observed_at+interval '1 second' WHERE provider='ldap'`); err != nil {
		t.Fatal(err)
	}
	refresh()
	if got := revision(); got[0] != removed[0] || got[1] == removed[1] {
		t.Fatalf("restoring expired direct grant %v -> %v", removed, got)
	}
}

func TestManagedCapacityUnderWriteFence(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(71); err != nil {
		t.Fatal(err)
	}
	s := NewAccessStore(pool)
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO local_users(id,username,password_phc,k8s_username,k8s_groups,roles)
 VALUES ('admin1','admin1','placeholder','admin1','{}','{admin}');
 INSERT INTO clusters(id,name,api_server_url,auth_data,is_local) VALUES ('hub','hub','in-cluster','opaque',true);
 UPDATE access_state SET pilot_enabled=true;
 INSERT INTO access_targets(target_id,generation,marker,mode) VALUES ('hub','local','marker','managed');
 INSERT INTO access_catalog(id,target_id,generation,namespace,namespace_uid,role_name,role_uid,rules_digest,binding_name,binding_uid)
 VALUES (gen_random_uuid(),'hub','local','dev','ns','kc-reader','role',repeat('a',64),'kc-reader','binding');
 INSERT INTO access_groups(provider,instance,name) SELECT 'ldap','corp','g'||n FROM generate_series(1,66)n;
 INSERT INTO access_grants(id,group_id,entry_id,starts_at,version,actor,reason)
 SELECT gen_random_uuid(),g.id,c.id,now(),1,'admin1','seed' FROM access_groups g CROSS JOIN access_catalog c;`)
	now := time.Now().UTC().Add(-time.Minute)
	identity := access.Identity{Provider: "ldap", Instance: "corp", Subject: "alice", ObservedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
	for i := 1; i <= 64; i++ {
		identity.Groups = append(identity.Groups, fmt.Sprintf("g%d", i))
	}
	alice, err := s.ObserveIdentity(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	bob := identity
	bob.Subject = "bob"
	bob.Groups = []string{"g1"}
	other, err := s.ObserveIdentity(ctx, bob)
	if err != nil {
		t.Fatal(err)
	}
	v := shadowView(t, s)
	change := access.Change{Reason: "65th grant", Add: []access.Grant{{PrincipalID: alice.ID, EntryID: v.Catalog[0].ID}}}
	if _, err := s.PreviewShadow(ctx, "admin1", change); !errors.Is(err, access.ErrCapacity) {
		t.Fatalf("preview did not refuse capacity: %v", err)
	}
	// Simulate a pre-pilot preview still present at the same policy revision.
	exec("UPDATE access_targets SET mode='shadow'")
	preview, err := s.PreviewShadow(ctx, "admin1", change)
	if err != nil {
		t.Fatal(err)
	}
	exec("UPDATE access_targets SET mode='managed'")
	if _, err := s.CommitShadow(ctx, "admin1", preview.ID, uuid.NewString()); !errors.Is(err, access.ErrCapacity) {
		t.Fatalf("commit did not recheck capacity: %v", err)
	}
	if got := shadowView(t, s); len(got.Grants) != 66 || got.Revision != v.Revision {
		t.Fatal("partial grant committed")
	}
	identity.Groups = append(identity.Groups[1:], "g65", "g66")
	identity.ObservedAt = now.Add(time.Second)
	identity.ExpiresAt = now.Add(11 * time.Minute)
	if _, err := s.ObserveIdentity(ctx, identity); !errors.Is(err, access.ErrCapacity) {
		t.Fatalf("over-capacity directory update: %v", err)
	}
	after := shadowView(t, s)
	current := access.ResolveShadow(after, alice.ID, time.Now())
	if len(current) != 63 || len(access.ResolveShadow(after, other.ID, time.Now())) != 1 {
		t.Fatal("unexpected surviving access", len(current))
	}
	for _, g := range after.Groups {
		if g.Name == "g1" || g.Name == "g65" || g.Name == "g66" {
			for _, src := range current {
				if src.GroupID == g.ID {
					t.Fatalf("kept rejected membership %s", g.Name)
				}
			}
		}
	}
	if after.Targets[0].Revision != v.Targets[0].Revision {
		t.Fatal("membership already covered by Bob invalidated the target")
	}
	for _, p := range after.Principals {
		if p.ID == alice.ID && !p.ExpiresAt.Equal(*alice.ExpiresAt) {
			t.Fatal("rejection extended previous evidence")
		}
	}
	if _, err := s.ObserveIdentity(ctx, identity); !errors.Is(err, ErrAccessStale) {
		t.Fatal("replayed rejected evidence", err)
	}
	exec("UPDATE access_principals SET expires_at=observed_at+interval '1 second' WHERE subject='alice'")
	identity.ObservedAt = now.Add(2 * time.Second)
	if _, err := s.ObserveIdentity(ctx, identity); !errors.Is(err, access.ErrCapacity) {
		t.Fatal(err)
	}
	after = shadowView(t, s)
	if len(access.ResolveShadow(after, alice.ID, time.Now())) != 0 || len(access.ResolveShadow(after, other.ID, time.Now())) != 1 {
		t.Fatal("rejected evidence restored expired grants")
	}
}
