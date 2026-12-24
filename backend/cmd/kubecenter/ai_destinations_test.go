package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/config"
)

func TestAIDestinations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "destinations.json")
	t.Setenv("KUBECENTER_AI_DESTINATIONSFILE", path)
	t.Setenv("KUBECENTER_AI_GATEWAYONLY", "true")
	t.Setenv("KUBECENTER_AI_PRIVATEONLY", "true")
	cfg, err := config.Load("")
	if err != nil || cfg.AI.DestinationsFile != path || !cfg.AI.GatewayOnly || !cfg.AI.PrivateOnly {
		t.Fatalf("destination config: %v", err)
	}
	load := func(data string) bool {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		return initAIRouter(nil, cfg.AI, "https://10.1.2.3:443") != nil
	}
	for _, data := range []string{
		`[]`, `null`, `[] {}`, `[{"endpoint":"https://gw.example","gateway":true,"proxy":true}]`,
		`[{"endpoint":"https://gw.example","gateway":true,"addresses":["10.1.2.3"]}]`,
		`[{"endpoint":"https://gw.example","gateway":true,"addresses":["8.8.8.8"]}]`,
		`[{"endpoint":"https://gw.example","gateway":true,"addresses":["10.1.2.4"],"caPem":"bad"}]`,
		`[{"endpoint":"https://gw.example","gateway":true,"addresses":["10.1.2.4"]},{"endpoint":"https://gw.example","addresses":["10.1.2.5"]}]`,
	} {
		if load(data) {
			t.Errorf("accepted %s", data)
		}
	}
	if !load(`[{"endpoint":"https://gw.example/v1","addresses":["10.1.2.4"],"gateway":true}]`) {
		t.Fatal("internal service rejected")
	}
	r := initAIRouter(nil, cfg.AI, "https://10.1.2.3:443")
	c := contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://GW.example:443/v1/", TrustRef: "internal"}
	if got, err := r.Prepare(c); err != nil || got.Endpoint != "https://gw.example/v1" {
		t.Fatalf("prepare: %+v %v", got, err)
	}
	cfg.AI = config.AIConfig{}
	r = initAIRouter(nil, cfg.AI, "https://api.example:6443")
	c.Endpoint, c.TrustRef = "https://api.example", ""
	if _, err := r.Prepare(c); err == nil {
		t.Fatal("accepted API hostname")
	}
}
