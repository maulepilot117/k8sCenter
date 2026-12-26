package ai

import (
	"bytes"
	"strings"
	"testing"
)

func TestInvestigationAnswerScreening(t *testing.T) {
	const name = "k8scenter-kubecenter-frontend"
	const pin = "apps/v1/deployments/dev/" + name + "/11111111-2222-4333-8444-555555555555"
	const ready = "The deployment " + name + " has 1 of 1 replicas ready."
	const marker = "[Sensitive value removed]"
	d, s := projectionFixture("restricted", "output", nil)
	d.Scope.Targets = []string{pin}
	d.Scope.ContextTarget = pin
	s.Scope = d.Scope
	s.investigationAnswer = true
	for _, tc := range []struct{ in, want string }{
		{ready, ready},
		{"Check dev/" + name + ".", "Check dev/" + name + "."},
		{"Target: " + pin, "Target: " + pin},
		{"Check Deployment/" + name, "Check Deployment/" + name},
		{"Déploiement " + name, "Déploiement " + name},
		{"Use blue-canary-73 for login.\npassword=blue-canary-73", ""},
		{"Use blue canary 73.\npassword=blue-canary-73", ""},
		{"Check the service account token\n= blue-canary-73", ""},
		{"Check the Kubernetes Secret.\r\n: blue-canary-73", ""},
		{"kubectl describe deployment/" + name, "kubectl describe deployment/" + name},
		{"Pod/" + name, ""},
		{"Check the Kubernetes Secret.", "Check the Kubernetes Secret."},
		{"A Kubernetes Secret is missing.", "A Kubernetes Secret is missing."},
		{"Check the service account token.", "Check the service account token."},
		{ready + "\nAuthorization: Bearer synthetic-canary", ready + "\n" + marker},
		{"Healthy.\npassword=synthetic-canary", "Healthy.\n" + marker},
		{"other-" + name, ""}, {name + "-other", ""}, {name + ".extra", ""}, {strings.ToUpper(name), ""},
		{"other/" + name, ""}, {"not-the-same-deployment-name-at-all", ""},
		{"Authorization: Bearer " + name, ""}, {"Check the Kubernetes Secret: foo", ""},
		{"Kubernetes Secret is abc", ""}, {"password=unsafe", ""}, {"Bearer synthetic-canary", ""},
		{"Healthy.\npassword=synthetic\ncanary", ""}, {"Healthy.\npassword=two words", ""},
		{"Healthy.\npassword=unsafe\nMore.", ""}, {"pass word: sensitive\npassword=x", ""},
		{"Healthy.\npassword=bad\\value", ""}, {"token: abc\n" + ready, ""},
		{"apiVersion: v1\nkind: Deployment\n" + ready, ""},
		{"secret=" + name, ""}, {"key: " + name, ""}, {"sk-abcdefgh " + ready, ""},
		{ready + "\x00", ""}, {ready + "\xff", ""},
	} {
		raw := []byte(tc.in)
		for i := 1; i < len(raw); i++ {
			e, err := ProjectStream(d, s, [][]byte{raw[:i], raw[i:]})
			if (err == nil) != (tc.want != "") || e.Available != (tc.want != "") || string(e.Sanitized) != tc.want {
				t.Errorf("input %q split %d: got %q, %v", tc.in, i, e.Sanitized, err)
				break
			}
		}
	}
	for _, kind := range []string{"prompt", "instructions", "memory", "output", "paste", "tool"} {
		strict := s
		strict.Kind = kind
		strict.investigationAnswer = false
		if kind == "tool" {
			strict.Tool = "diagnose"
		}
		for _, raw := range []string{ready, "Check the Kubernetes Secret.", "Healthy.\npassword=unsafe"} {
			if e, err := ProjectStream(d, strict, [][]byte{[]byte(raw)}); err == nil || len(e.Sanitized) != 0 {
				t.Errorf("relaxed %s", kind)
			}
		}
	}
	dotted := name + ".prod"
	netPin := "networking.k8s.io/v1/networkpolicies/dev/web/11111111-2222-4333-8444-555555555555"
	d.Scope.ContextTarget = ""
	d.Scope.Targets = []string{"apps/v1/deployments/dev/" + dotted + "/uid", netPin}
	s.Scope = d.Scope
	for _, value := range []string{dotted, netPin} {
		if e, err := ProjectStream(d, s, [][]byte{[]byte(value)}); err != nil || string(e.Sanitized) != value {
			t.Errorf("rejected dotted identifier %s", value)
		}
	}
	suspect := "ghp-" + name
	d.Scope.Targets = []string{"apps/v1/deployments/dev/" + suspect + "/uid"}
	s.Scope = d.Scope
	if _, err := ProjectStream(d, s, [][]byte{[]byte("Deployment/" + suspect)}); err == nil {
		t.Error("resource prefix hid credential syntax")
	}
	d.Scope.Targets = []string{pin}
	d.Scope.ContextTarget = "apps/v1/deployments/dev/another/id"
	d.Scope.Targets = append(d.Scope.Targets, d.Scope.ContextTarget)
	s.Scope = d.Scope
	if _, err := ProjectStream(d, s, [][]byte{[]byte(ready)}); err == nil {
		t.Error("accepted an out-of-context pin")
	}
	d.Scope.MaxBytes = 36
	s.Scope = d.Scope
	if _, err := ProjectStream(d, s, [][]byte{[]byte("OK.\npassword="), bytes.Repeat([]byte("a"), 64)}); err == nil {
		t.Error("redaction bypassed raw byte cap")
	}
}
