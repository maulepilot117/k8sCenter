package main

import (
	"github.com/kubecenter/kubecenter/internal/config"
	"testing"
)

func TestAICapacity(t *testing.T) {
	for _, tc := range []struct {
		enabled                    bool
		max, min, ordinary, worker int
	}{
		{false, 0, 0, 0, 0}, {false, 10, 2, 10, 0}, {true, 3, 1, 3, 0}, {true, 10, 2, 7, 3}, {true, 10, 9, 10, 0}, {true, 100, 1, 84, 16},
	} {
		c := &config.Config{}
		c.AI.Enabled = tc.enabled
		c.Database.MaxConns, c.Database.MinConns = tc.max, tc.min
		core, aiMax := aiPoolSizes(c)
		if int(core) != tc.ordinary || int(aiMax) != tc.worker || int(core+aiMax) > tc.max {
			t.Fatalf("%+v got %d + %d", tc, core, aiMax)
		}
	}
	for _, tc := range []struct {
		a    config.AIConfig
		want int64
	}{
		{config.AIConfig{}, 256 << 20}, {config.AIConfig{Profile: "homelab"}, 256 << 20}, {config.AIConfig{Profile: "standard"}, 0},
		{config.AIConfig{ContentQuotaMiB: 32}, 32 << 20}, {config.AIConfig{ContentQuotaMiB: -1}, -1}, {config.AIConfig{Profile: "unknown"}, -1},
	} {
		if got := aiContentLimit(tc.a); got != tc.want {
			t.Fatalf("quota got %d want %d", got, tc.want)
		}
	}
}
