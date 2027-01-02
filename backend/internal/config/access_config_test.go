package config

import "testing"

func TestAccessConfig(t *testing.T) {
	c, err := Load("")
	if err != nil || c.Auth.LocalUserGroupReviewed || c.PrivateEndpoints != "" {
		t.Fatalf("access defaults must be opt-in (load error: %v)", err)
	}
	const endpoints = `[{"url":"https://api.example:6443","cidrs":["10.1.1.0/24","10.1.2.0/24"]}]`
	t.Setenv("KUBECENTER_AUTH_LOCALUSERGROUPREVIEWED", "true")
	t.Setenv("KUBECENTER_PRIVATEENDPOINTS", endpoints)
	c, err = Load("")
	if err != nil || !c.Auth.LocalUserGroupReviewed || c.PrivateEndpoints != endpoints {
		t.Fatalf("access environment not loaded (load error: %v)", err)
	}
}
