package config

import "testing"

func TestAICanaryConfig(t *testing.T) {
	for _, v := range []string{"false", "true"} {
		t.Setenv("KUBECENTER_AI_REMEDIATIONCANARY", v)
		cfg, err := Load("")
		if err != nil || cfg.AI.RemediationCanary != (v == "true") {
			t.Fatal(v, err)
		}
	}
}
