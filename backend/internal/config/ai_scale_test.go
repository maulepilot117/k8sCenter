package config

import "testing"

func TestScaleApprovalSwitch(t *testing.T) {
	for _, value := range []string{"false", "true"} {
		t.Setenv("KUBECENTER_AI_DISABLESCALEAPPROVAL", value)
		cfg, err := Load("")
		if err != nil || cfg.AI.DisableScaleApproval != (value == "true") {
			t.Fatal(value, err)
		}
	}
}
