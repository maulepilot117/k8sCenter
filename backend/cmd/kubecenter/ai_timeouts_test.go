package main

import (
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/config"
)

func TestAIModelTimeoutConfig(t *testing.T) {
	check := func(want ai.ModelTimeouts) {
		t.Helper()
		cfg, err := config.Load("")
		if err != nil {
			t.Fatal(err)
		}
		router := initAIRouter(nil, cfg.AI, "https://api.example:6443")
		if router == nil || router.Destinations.ModelTimeouts != want {
			t.Fatalf("model timeout settings did not reach router: %+v", cfg.AI.ModelConnectTimeout)
		}
	}
	check(ai.ModelTimeouts{Connect: 15 * time.Second, FirstResponse: 300 * time.Second, Idle: 120 * time.Second})
	t.Setenv("KUBECENTER_AI_MODELCONNECTTIMEOUT", "40s")
	t.Setenv("KUBECENTER_AI_MODELFIRSTRESPONSETIMEOUT", "10m")
	t.Setenv("KUBECENTER_AI_MODELIDLETIMEOUT", "3m")
	check(ai.ModelTimeouts{Connect: 40 * time.Second, FirstResponse: 10 * time.Minute, Idle: 3 * time.Minute})
	for _, bad := range []string{"0s", "-1s", "invalid"} {
		t.Setenv("KUBECENTER_AI_MODELIDLETIMEOUT", bad)
		if _, err := config.Load(""); err == nil {
			t.Errorf("accepted invalid idle timeout %q", bad)
		}
	}
}
