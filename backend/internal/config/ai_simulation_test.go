package config

import "testing"

func TestAISimulationConfig(t *testing.T) {
	for _, value := range []string{"false", "true"} {
		t.Setenv("KUBECENTER_AI_SIMULATION", value)
		cfg, err := Load("")
		if err != nil || cfg.AI.Simulation != (value == "true") {
			t.Fatalf("simulation=%s: %v", value, err)
		}
	}
}
