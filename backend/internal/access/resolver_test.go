package access

import (
	"testing"
	"time"
)

func sampleShadow(at time.Time) Snapshot {
	expires := at.Add(10 * time.Minute)
	return Snapshot{
		Revision:    1,
		Principals:  []Principal{{ID: "alice", Provider: "oidc", Instance: "issuer", Subject: "sub", ObservedAt: at, ExpiresAt: &expires}},
		Groups:      []Group{{ID: "ops", Provider: "oidc", Instance: "issuer", Name: "team"}},
		Memberships: []Membership{{PrincipalID: "alice", GroupID: "ops"}},
		Targets:     []Target{{ID: "prod", Generation: "one", Current: true, Marker: "uuid"}},
		Catalog:     []Entry{{ID: "entry", TargetID: "prod", Generation: "one", Namespace: "payments", NamespaceUID: "ns", Role: "reader", RoleUID: "role", RulesDigest: "digest", BindingName: "reader", BindingUID: "binding", Approved: true}},
		Grants:      []Grant{{ID: "a", PrincipalID: "alice", EntryID: "entry", StartsAt: at}, {ID: "b", GroupID: "ops", EntryID: "entry", StartsAt: at}},
	}
}

func TestResolveShadowSources(t *testing.T) {
	at := time.Now()
	for _, tc := range []struct {
		name string
		edit func(*Snapshot)
		want string
	}{
		{"overlap", func(*Snapshot) {}, "ab"},
		{"direct retired", func(s *Snapshot) { s.Grants[0].RevokedAt = &at }, "b"},
		{"group retired", func(s *Snapshot) { s.Grants[1].RevokedAt = &at }, "a"},
		{"lost membership", func(s *Snapshot) { s.Memberships = nil }, "a"},
		{"other provider", func(s *Snapshot) { s.Groups[0].Instance = "different" }, "a"},
		{"expired", func(s *Snapshot) { s.Grants[0].ExpiresAt = &at }, "b"},
		{"future", func(s *Snapshot) { s.Grants[1].StartsAt = at.Add(time.Second) }, "a"},
		{"expired evidence", func(s *Snapshot) { s.Principals[0].ExpiresAt = &at }, ""},
		{"suspension", func(s *Snapshot) { s.Principals[0].Suspended = true }, ""},
		{"replaced", func(s *Snapshot) { s.Targets[0].Generation = "new" }, ""},
		{"unapproved", func(s *Snapshot) { s.Catalog[0].Approved = false }, ""},
		{"no namespace pin", func(s *Snapshot) { s.Catalog[0].NamespaceUID = "" }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sampleShadow(at)
			tc.edit(&s)
			got := ""
			for _, src := range ResolveShadow(s, "alice", at) {
				got += src.GrantID
			}
			if got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestIdentityEvidence(t *testing.T) {
	now := time.Now()
	base := Identity{Provider: "ldap", Instance: "idp", Subject: "stable", ObservedAt: now, ExpiresAt: now.Add(15 * time.Minute)}
	if !base.Valid() {
		t.Fatal("valid directory evidence rejected")
	}
	for _, change := range []func(*Identity){
		func(i *Identity) { i.Subject = "" },
		func(i *Identity) { i.Instance = "" },
		func(i *Identity) { i.ExpiresAt = i.ExpiresAt.Add(time.Second) },
		func(i *Identity) { i.Groups = []string{""} },
		func(i *Identity) { i.Provider = "local"; i.Instance = "local" },
	} {
		i := base
		change(&i)
		if i.Valid() {
			t.Errorf("invalid evidence accepted: %+v", i)
		}
	}
}
