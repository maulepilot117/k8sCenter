package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUnindexedProviders(t *testing.T) {
	t.Setenv("KUBECENTER_AUTH_LDAP_ID", "test-only")
	t.Setenv("KUBECENTER_AUTH_LDAP_URL", "ldaps://test.invalid")
	t.Setenv("KUBECENTER_AUTH_LDAP_USERATTRIBUTES", "uid, mail")
	t.Setenv("KUBECENTER_AUTH_OIDC_ID", "legacy")
	t.Setenv("KUBECENTER_AUTH_OIDC_ISSUERURL", "https://test.invalid")
	t.Setenv("KUBECENTER_AUTH_OIDC_SCOPES", "openid, groups")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	ldap, oidc := cfg.Auth.LDAP, cfg.Auth.OIDC
	if len(ldap) != 1 || ldap[0].ID != "test-only" || ldap[0].URL != "ldaps://test.invalid" || !slices.Equal(ldap[0].UserAttributes, []string{"uid", "mail"}) {
		t.Error("unindexed LDAP fields must configure provider zero")
	}
	if len(oidc) != 1 || oidc[0].ID != "legacy" || oidc[0].IssuerURL != "https://test.invalid" || !slices.Equal(oidc[0].Scopes, []string{"openid", "groups"}) {
		t.Error("unindexed OIDC fields must configure provider zero")
	}
}

func TestUnindexedProviderOverridesFirstEntry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("auth:\n  ldap:\n    - id: first\n      url: ldaps://first.invalid\n    - id: second\n      url: ldaps://second.invalid\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECENTER_AUTH_LDAP_URL", "ldaps://override.invalid")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if ldap := cfg.Auth.LDAP; len(ldap) != 2 || ldap[0].ID != "first" || ldap[0].URL != "ldaps://override.invalid" || ldap[1].URL != "ldaps://second.invalid" {
		t.Error("unindexed override lost unrelated file settings")
	}
}

func TestUnindexedProvidersRejectMixedOrMalformedIndexes(t *testing.T) {
	for _, provider := range []string{"LDAP", "OIDC"} {
		prefix := "KUBECENTER_AUTH_" + provider + "_"
		t.Run(provider+"/mixed", func(t *testing.T) {
			t.Setenv(prefix+"ID", "unindexed")
			t.Setenv(prefix+"0_ID", "indexed")
			if _, err := Load(""); err == nil {
				t.Fatal("mixed provider styles accepted")
			}
		})
		for _, key := range []string{"BAD_ID", "ID_ID", "0"} {
			t.Run(provider+"/"+key, func(t *testing.T) {
				t.Setenv(prefix+key, "test")
				if _, err := Load(""); err == nil {
					t.Fatal("malformed provider index accepted")
				}
			})
		}
	}
}

func TestIndexedProviders(t *testing.T) {
	t.Setenv("KUBECENTER_AUTH_LDAP_1_ID", "secondary")
	t.Setenv("KUBECENTER_AUTH_LDAP_1_URL", "ldap://secondary.example:389")
	t.Setenv("KUBECENTER_AUTH_LDAP_1_STARTTLS", "true")
	t.Setenv("KUBECENTER_AUTH_LDAP_1_IMMUTABLEIDATTR", "objectGUID")
	t.Setenv("KUBECENTER_AUTH_LDAP_0_ID", "primary")
	t.Setenv("KUBECENTER_AUTH_LDAP_0_URL", "ldaps://primary.example:636")
	t.Setenv("KUBECENTER_AUTH_LDAP_0_IMMUTABLEIDATTR", "entryUUID")
	t.Setenv("KUBECENTER_AUTH_LDAP_0_USERATTRIBUTES", "uid, mail")
	t.Setenv("KUBECENTER_AUTH_LDAP_0_BINDDN", "cn=test,dc=example,dc=com")
	t.Setenv("KUBECENTER_AUTH_OIDC_0_ID", "alpha")
	t.Setenv("KUBECENTER_AUTH_OIDC_0_ISSUERURL", "https://alpha.example")
	t.Setenv("KUBECENTER_AUTH_OIDC_0_SCOPES", "openid,groups")
	t.Setenv("KUBECENTER_AUTH_OIDC_1_ID", "beta")
	t.Setenv("KUBECENTER_AUTH_OIDC_1_CLIENTID", "client-b")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	ldap, oidc := cfg.Auth.LDAP, cfg.Auth.OIDC
	if len(ldap) != 2 || ldap[0].ID != "primary" || ldap[0].URL != "ldaps://primary.example:636" || ldap[0].ImmutableIDAttr != "entryUUID" || !slices.Equal(ldap[0].UserAttributes, []string{"uid", "mail"}) || ldap[0].BindDN != "cn=test,dc=example,dc=com" || ldap[1].ID != "secondary" || !ldap[1].StartTLS || ldap[1].ImmutableIDAttr != "objectGUID" {
		t.Error("LDAP provider values lost or misordered")
	}
	if len(oidc) != 2 || oidc[0].ID != "alpha" || oidc[0].IssuerURL != "https://alpha.example" || !slices.Equal(oidc[0].Scopes, []string{"openid", "groups"}) || oidc[1].ID != "beta" || oidc[1].ClientID != "client-b" {
		t.Error("OIDC provider values lost or misordered")
	}
	t.Setenv("KUBECENTER_AUTH_LDAP_1_STARTTLS", "false")
	if _, err = Load(""); err == nil || !strings.Contains(err.Error(), "secondary") {
		t.Fatalf("plaintext second provider must fail validation, got %v", err)
	}
}

func TestIndexedProvidersOverrideFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`auth:
  ldap:
    - id: first
      url: ldaps://first.example
      immutableIDAttr: old
      userAttributes: [uid, mail]
    - id: second
      url: ldaps://second.example
  oidc:
    - id: original
      clientID: from-file
      scopes: [openid]
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECENTER_AUTH_LDAP_0_IMMUTABLEIDATTR", "entryUUID")
	t.Setenv("KUBECENTER_AUTH_LDAP_0_USERATTRIBUTES", "cn")
	t.Setenv("KUBECENTER_AUTH_OIDC_0_CLIENTID", "override")
	t.Setenv("KUBECENTER_AUTH_OIDC_1_ID", "appended")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ldap, oidc := cfg.Auth.LDAP, cfg.Auth.OIDC
	if len(ldap) != 2 || ldap[0].ID != "first" || ldap[0].ImmutableIDAttr != "entryUUID" || !slices.Equal(ldap[0].UserAttributes, []string{"cn"}) || ldap[1].ID != "second" || ldap[1].URL != "ldaps://second.example" {
		t.Error("file LDAP values or overrides were lost")
	}
	if len(oidc) != 2 || oidc[0].ID != "original" || oidc[0].ClientID != "override" || !slices.Equal(oidc[0].Scopes, []string{"openid"}) || oidc[1].ID != "appended" {
		t.Error("file OIDC values or overrides were lost")
	}
}

func TestIndexedProvidersRejectHoles(t *testing.T) {
	for _, index := range []string{"1", "00", "-1", "9999999999999999999999999"} {
		t.Run(index, func(t *testing.T) {
			t.Setenv("KUBECENTER_AUTH_LDAP_"+index+"_ID", "test")
			if _, err := Load(""); err == nil {
				t.Fatal("invalid provider index accepted")
			}
		})
	}
}
