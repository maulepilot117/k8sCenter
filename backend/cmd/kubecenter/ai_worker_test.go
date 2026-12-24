package main

import (
	"slices"
	"testing"

	"github.com/kubecenter/kubecenter/internal/config"
)

func TestAIWorkerConfig(t *testing.T) {
	for name, value := range map[string]string{
		"AI_ENABLED": "true", "AI_WORKERENABLED": "true", "AI_WORKERSHARED": "0", "AI_WORKERINTERACTIVE": "2", "AI_WORKERBACKGROUND": "2", "AI_KEYFILE": "/etc/kubecenter/ai-key/keys.json",
	} {
		t.Setenv("KUBECENTER_"+name, value)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(workerPools(cfg), []string{"interactive", "background"}) || cfg.AI.WorkerInteractive != 2 || cfg.AI.WorkerBackground != 2 {
		t.Fatal("missing split configuration")
	}
	cfg.AI.WorkerShared = 1
	if workerPools(cfg) != nil {
		t.Fatal("mixed profiles")
	}
	cfg.AI.WorkerInteractive, cfg.AI.WorkerBackground = 0, 0
	if !slices.Equal(workerPools(cfg), []string{"shared"}) {
		t.Fatal("missing shared configuration")
	}
	for _, disable := range []func(*config.Config){
		func(c *config.Config) { c.AI.Enabled = false },
		func(c *config.Config) { c.AI.WorkerEnabled = false },
		func(c *config.Config) { c.AI.WorkerShared = 2 },
		func(c *config.Config) { c.Server.Port = 9443 },
	} {
		c := *cfg
		disable(&c)
		if workerPools(&c) != nil {
			t.Fatal("started listener on invalid configuration")
		}
	}
}
