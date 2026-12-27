package ai

import (
	"bytes"
	"strings"
	"testing"
)

func TestAnswerProse(t *testing.T) {
	const name = "k8scenter-kubecenter-frontend"
	const pin = "apps/v1/deployments/dev/" + name + ".prod/uid"
	d, s := projectionFixture("restricted", "output", nil)
	d.Scope.Targets = []string{"apps/v1/deployments/dev/" + name + "/uid", pin}
	s.Scope = d.Scope
	s.investigationAnswer = true
	for _, prose := range []string{
		"Déploiement " + name + " ✓ passes basic health checks. Check for missing ConfigMaps or Secrets. No restarts.",
		"Metadata: " + pin + "\r\nCheck Deployment/" + name + ".prod for missing Secret references.",
		"Check the service account token. A Kubernetes Secret is missing. Inspect events next.",
		"Verify imagePullSecrets and any referenced Secrets before changing the workload.",
		"Inspect Secrets in prod. Check the service account token for alice.",
		"Current value: 3. Check for missing ConfigMaps or Secrets.",
		"Metadata: basic health checks passed. Current value: 3. Check Secrets.",
		"Check for missing ConfigMaps or Secrets. **Next** inspect the deployment.",
		"Service account token is missing.\r\n- **Étape-2** inspect events.",
		"**Metadata:**\n- " + name + " has no missing Secrets.\n- Run basic checks.",
	} {
		if safeText([]byte(prose)) {
			t.Fatal("outbound inspection unexpectedly accepted answer-only prose")
		}
		for i := 1; i < len(prose); i++ {
			e, err := ProjectStream(d, s, [][]byte{[]byte(prose[:i]), []byte(prose[i:])})
			if err != nil || !e.Available || string(e.Sanitized) != prose {
				t.Fatalf("lost prose %q at byte %d", prose, i)
			}
		}
	}
}

func TestAnswerBoundary(t *testing.T) {
	d, s := projectionFixture("restricted", "output", nil)
	s.investigationAnswer = true
	for name, input := range map[string]string{
		"header":                  "Bearer blocked-canary",
		"short basic":             "Basic dTpw",
		"authorization header":    "Authorization: Basic dTpw",
		"wrapped basic":           "Basic\r\ndTpw",
		"wrapped value":           "Check Secrets.\r\npassword=one\r\ntwo",
		"wrapped assignment":      "Check for missing ConfigMaps or Secrets.\r\n: tiny",
		"quoted":                  "Check the Kubernetes Secret.\r\npassword=\"tiny\"",
		"quoted key":              "Metadata: 'secret' : 'tiny'",
		"json":                    `{"secrets":"tiny"}`,
		"encoded key":             `{"se\u0063ret":"tiny"}`,
		"URI":                     "foo?se%63ret=tiny",
		"obfuscated":              "s.e.c.r.e.t=tiny",
		"normalized assignment":   "Check Secrets：tiny",
		"compound":                "client_secret=tiny",
		"short assignment":        "Secret = x",
		"short value":             "Kubernetes Secret is x",
		"bare value":              "Kubernetes Secret tiny",
		"metadata":                `{"metadata":{"name":"tiny"}}`,
		"embedded metadata":       "Check metadata: {name: tiny}",
		"nested metadata":         "metadata:\n  name: tiny",
		"unquoted metadata":       "metadata: name: tiny",
		"modified short header":   "Basic health=",
		"reference assignment":    "Inspect Secret references: tiny",
		"qualified token":         "Service account token for alice: blue-canary-73",
		"qualified secret":        "Secret in prod = blue-canary-73",
		"qualified dotted name":   "Service account token for alice.prod: tiny",
		"qualified new line":      "Service account token for alice\r\n: tiny",
		"qualified punctuation":   "Secret in prod.\r\n= tiny",
		"qualified bullet":        "Service account token for alice.\r\n- : tiny",
		"qualified split":         "Service account token for\r\nalice: tiny",
		"qualified normalization": "Secret in prod： tiny",
		"qualified status":        "Secret in prod is tiny",
		"qualified comma":         "Service account token, for alice: tiny",
		"qualified semicolon":     "Service account token; in prod = tiny",
		"qualified mixed":         "Check Secrets and service account tokens for alice = tiny",
		"inline YAML comment":     "metadata: # workload\n  name: tiny",
		"next line":               "Service account token for alice.\r\nValue: blue-canary-73",
		"next bullet":             "Service account token for alice.\r\n- Value: blue-canary-73",
		"next contents":           "Check Secrets. * Contents = tiny",
		"next formatted":          "Inspect Secrets. **Value:** tiny",
		"next bold":               "Inspect Secrets. **Next** : tiny",
		"next bold label":         "Inspect Secrets. **Next** Value: tiny",
		"next dash":               "Inspect Secrets. - : tiny",
		"next normalized":         "Inspect Secrets. - Ｖａｌｕｅ： tiny",
		"next fragmented":         "Inspect Secrets. - V a l u e = tiny",
		"next wrapped assignment": "Check Secrets. Contents\r\n= tiny",
		"next markdown":           "Check Secrets. - **Contents**: tiny",
		"formatted value":         "Service account token for alice. **Value** is blue-canary-73",
		"formatted contents":      "Check Secrets.\r\n- **Contents** are tiny",
		"split value":             "Check Secrets. V a l\r\nue is tiny",
		"normalized contents":     "Check Secrets. Ｃｏｎｔｅｎｔｓ ａｒｅ tiny",
		"ambiguous value":         "Check Secrets. Actual value follows on the next line.\r\ntiny",
		"before next reference":   "Check Secrets. Value is tiny. Inspect Secrets.",
		"reverse disclosure":      "Value: blue-canary-73 is the service account token for alice.",
		"reverse bare ending":     "Value: blue-canary-73 is the service account token",
		"reverse contents":        "Ｃｏｎｔｅｎｔｓ are tiny. Check Secrets.",
		"reverse free form":       "Current value: blue-canary-73. Check Secrets.",
		"incomplete metric":       "Current value: 3.blue-canary-73. Check Secrets.",
		"metric then disclosure":  "Current value: 3. Value is tiny. Check Secrets.",
		"metric after reference":  "Check Secrets. Current value: 3.",
		"repeated masked word":    "Check for missing Secrets.\npassword=Secrets",
		"repeated normalized":     "Check Secrets. blüe-canary-73\npassword=blue-canary-73",
		"private key":             "-----BEGIN RSA PRIVATE KEY-----",
		"manifest":                "Metadata: ready\nkind: Deployment",
		"opaque":                  "Check Secrets. QA7bf6-XqyR19_zx8-Ng0Ed_abCdeY5F",
		"repeated":                "Check Secrets. Blue canary 73.\r\npassword=blue-canary-73",
		"redaction leaves header": "Basic dTpw\r\npassword=tiny",
	} {
		for i := 1; i < len(input); i++ {
			e, err := ProjectStream(d, s, [][]byte{[]byte(input[:i]), []byte(input[i:])})
			if err == nil || e.Available || len(e.Sanitized) != 0 {
				t.Fatalf("%s returned content at byte %d", name, i)
			}
		}
	}
	const safe = "Check for missing ConfigMaps or Secrets.\r\n"
	raw := []byte(safe + "Authorization: Bearer " + projectionCanary + "\r\n")
	for i := 1; i < len(raw); i++ {
		e, err := ProjectStream(d, s, [][]byte{raw[:i], raw[i:]})
		if err != nil || !e.Available || string(e.Sanitized) != safe+"[Sensitive value removed]" {
			t.Fatalf("redaction lost prose or retained content at byte %d", i)
		}
	}
}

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
