package helm

import (
	"reflect"
	"testing"

	"k8s.io/client-go/rest"
)

func TestRESTGetter_KeepsImpersonationAndNamespace(t *testing.T) {
	cfg := &rest.Config{
		Host:        "https://x.example",
		Impersonate: rest.ImpersonationConfig{UserName: "alice", Groups: []string{"devs"}},
	}
	g := newRESTGetter(cfg, "team-a")
	got, err := g.ToRESTConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Impersonate, cfg.Impersonate) {
		t.Fatalf("impersonate = %+v, want %+v", got.Impersonate, cfg.Impersonate)
	}
	got.Impersonate.UserName = "mallory"
	if cfg.Impersonate.UserName != "alice" {
		t.Fatal("ToRESTConfig returned the shared config, not a copy")
	}
	ns, _, err := g.ToRawKubeConfigLoader().Namespace()
	if err != nil || ns != "team-a" {
		t.Fatalf("namespace = %q, %v", ns, err)
	}
}
