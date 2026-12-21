package k8s

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"k8s.io/client-go/rest"
)

func newRESTConfigRouter() *ClusterRouter {
	f := &ClientFactory{baseConfig: &rest.Config{Host: "https://local.example"}}
	return NewClusterRouter(f, nil, "", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestRESTConfigForCluster_LocalImpersonates(t *testing.T) {
	r := newRESTConfigRouter()
	for _, id := range []string{"local", ""} {
		cfg, err := r.RESTConfigForCluster(context.Background(), id, "alice", []string{"devs"})
		if err != nil {
			t.Fatalf("%q: %v", id, err)
		}
		if cfg.Impersonate.UserName != "alice" || !reflect.DeepEqual(cfg.Impersonate.Groups, []string{"devs"}) {
			t.Fatalf("%q: impersonate = %+v", id, cfg.Impersonate)
		}
		cfg.Impersonate.UserName = "mallory"
		cfg.Host = "changed"
		// nolint:cluster-routing test inspects the local factory directly
		if base := r.localFactory.BaseConfig(); base.Impersonate.UserName != "" || base.Host != "https://local.example" {
			t.Fatalf("mutating the result changed the base config: %+v", base)
		}
	}
}

func TestRESTConfigForCluster_RemoteWithoutStoreFailsClosed(t *testing.T) {
	cfg, err := newRESTConfigRouter().RESTConfigForCluster(context.Background(), "remote-1", "alice", nil)
	if err == nil || cfg != nil {
		t.Fatalf("want error and nil config, got %v, %v", cfg, err)
	}
}

func TestRESTConfigForCluster_LocalRefusesEmptyUser(t *testing.T) {
	cfg, err := newRESTConfigRouter().RESTConfigForCluster(context.Background(), "local", "", []string{"devs"})
	if err == nil || cfg != nil {
		t.Fatalf("want error and nil config, got %v, %v", cfg, err)
	}
}
