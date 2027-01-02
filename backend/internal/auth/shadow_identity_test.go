package auth

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
)

func TestShadowIdentityOIDC(t *testing.T) {
	at := time.Now()
	claims := &oidcClaims{Email: "operator@example.org"}
	p := &OIDCProvider{Config: OIDCProviderConfig{ID: "corp", IssuerURL: "https://id.example.org", GroupsPrefix: "id:"}}
	g := []string{"team"}
	u := p.mapClaimsToUser(claims, g, "stable-subject")
	g[0] = "changed"
	id, ok := u.ShadowIdentity(at)
	if !ok || !id.Valid() || id.Subject != "stable-subject" || !slices.Equal(id.Groups, []string{"team"}) || !id.ExpiresAt.Equal(at.Add(15*time.Minute)) {
		t.Fatalf("wrong evidence: %+v", id)
	}
	if !slices.Equal(u.KubernetesGroups, []string{"k8scenter:users", "id:team"}) {
		t.Fatal("legacy groups changed")
	}
	p.Config.IssuerURL = "https://another.example.org"
	other, _ := p.mapClaimsToUser(claims, nil, "stable-subject").ShadowIdentity(at)
	if id.Instance == other.Instance {
		t.Fatal("different issuers share an instance")
	}
	b, err := json.Marshal(u)
	if err != nil || strings.Contains(string(b), id.Instance) {
		t.Fatal("shadow identity should stay internal")
	}
	var restored User
	if err := json.Unmarshal(b, &restored); err != nil {
		t.Fatal(err)
	}
	if _, ok := restored.ShadowIdentity(at); ok {
		t.Fatal("serialized claims must not stand in for evidence")
	}
}

func TestShadowIdentityLDAP(t *testing.T) {
	cfg := LDAPProviderConfig{ID: "corp", URL: "ldaps://directory.example.org", ImmutableIDAttr: "objectGUID"}
	p := NewLDAPProvider(cfg, testLogger())
	if !slices.Contains(p.config.UserAttributes, "objectGUID") {
		t.Fatal("stable attribute not requested")
	}
	entry := ldap.NewEntry("uid=alice,dc=example", map[string][]string{"uid": {"alice"}, "objectguid": {"\x00\xffX"}})
	before, ok := p.mapLoginUser(nil, entry, true).ShadowIdentity(time.Now())
	if !ok || !before.Valid() {
		t.Fatal("missing immutable identity")
	}
	entry.DN = "uid=alice,ou=new,dc=example"
	after, _ := p.mapLoginUser(nil, entry, true).ShadowIdentity(time.Now())
	if before.Subject != after.Subject {
		t.Fatal("DN rename changed identity")
	}
	for _, v := range [][]string{nil, {""}, {"a", "b"}} {
		entry = ldap.NewEntry("uid=alice", map[string][]string{"objectGUID": v})
		if _, ok := p.mapLoginUser(nil, entry, true).ShadowIdentity(time.Now()); ok {
			t.Fatal("ambiguous or empty identity was accepted")
		}
	}
}

func TestShadowLDAPGroupKeys(t *testing.T) {
	p := NewLDAPProvider(LDAPProviderConfig{ID: "corp", ImmutableIDAttr: "entryUUID", GroupBaseDN: "dc=example", GroupFilter: "(member={0})", GroupNameAttr: "cn"}, testLogger())
	keys := []string{"CN=team,OU=sales,DC=example", "CN=team,OU=ops,DC=example"}
	entry := ldap.NewEntry("uid=a,dc=example", map[string][]string{"uid": {"a"}, "entryUUID": {"stable"}, "memberOf": keys})
	user := p.mapLoginUser(nil, entry, true)
	if id, ok := user.ShadowIdentity(time.Now()); !ok || !slices.Equal(id.Groups, keys) || id.KubernetesUsername != "a" {
		t.Fatalf("missing exact DNs: %+v", id)
	}
	if _, ok := p.mapLoginUser(nil, entry, false).ShadowIdentity(time.Now()); ok {
		t.Fatal("user referrals accepted")
	}
	entry = ldap.NewEntry("uid=a,dc=example", map[string][]string{"uid": {"a"}, "entryUUID": {"stable"}})
	res := &ldap.SearchResult{}
	for _, dn := range keys {
		res.Entries = append(res.Entries, ldap.NewEntry(dn, map[string][]string{"cn": {"team"}}))
	}
	search := func(*ldap.SearchRequest) (*ldap.SearchResult, error) { return res, nil }
	if id, ok := p.mapLoginUser(search, entry, true).ShadowIdentity(time.Now()); !ok || !slices.Equal(id.Groups, keys) {
		t.Fatalf("missing search DNs: %+v", id)
	}
	res.Referrals = []string{"ldaps://other.example"}
	if _, ok := p.mapLoginUser(search, entry, true).ShadowIdentity(time.Now()); ok {
		t.Fatal("group referrals accepted")
	}
	failed := p.mapLoginUser(func(*ldap.SearchRequest) (*ldap.SearchResult, error) { return nil, ErrLDAPTransient }, entry, true)
	if _, ok := failed.ShadowIdentity(time.Now()); ok || failed.KubernetesUsername != "a" {
		t.Fatal("failed search should skip only the observation")
	}
	res.Referrals = nil
	entry.Attributes = append(entry.Attributes, ldap.NewEntryAttribute("memberOf;range=0-99", keys))
	if _, ok := p.mapLoginUser(search, entry, true).ShadowIdentity(time.Now()); ok {
		t.Fatal("ranged attribute accepted")
	}
}

func TestShadowIdentityLocal(t *testing.T) {
	u := &User{Provider: "local", ID: "stable", Username: "renamed", KubernetesUsername: "different", KubernetesGroups: []string{"legacy"}}
	id, ok := u.ShadowIdentity(time.Now())
	if !ok || !id.Valid() || id.Subject != u.ID || id.Instance != "local" || len(id.Groups) != 0 {
		t.Fatalf("wrong identity %+v", id)
	}
}
