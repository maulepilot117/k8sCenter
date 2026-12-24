package wizard

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

func TestPolicyWizardInput_Validate(t *testing.T) {
	tests := []struct {
		name      string
		input     PolicyWizardInput
		wantField string // expected error field (empty = no error expected)
	}{
		{
			name:      "unknown template",
			input:     PolicyWizardInput{TemplateID: "nonexistent", Engine: "kyverno", Name: "test", Action: "Audit"},
			wantField: "templateId",
		},
		{
			name:      "invalid engine",
			input:     PolicyWizardInput{TemplateID: "disallow-privileged", Engine: "invalid", Name: "test", Action: "Audit", TargetKinds: []string{"Pod"}},
			wantField: "engine",
		},
		{
			name:      "empty name",
			input:     PolicyWizardInput{TemplateID: "disallow-privileged", Engine: "kyverno", Name: "", Action: "Audit", TargetKinds: []string{"Pod"}},
			wantField: "name",
		},
		{
			name:      "invalid DNS name",
			input:     PolicyWizardInput{TemplateID: "disallow-privileged", Engine: "kyverno", Name: "INVALID", Action: "Audit", TargetKinds: []string{"Pod"}},
			wantField: "name",
		},
		{
			name:      "invalid kyverno action",
			input:     PolicyWizardInput{TemplateID: "disallow-privileged", Engine: "kyverno", Name: "test", Action: "deny", TargetKinds: []string{"Pod"}},
			wantField: "action",
		},
		{
			name:      "invalid gatekeeper action",
			input:     PolicyWizardInput{TemplateID: "disallow-privileged", Engine: "gatekeeper", Name: "test", Action: "Enforce", TargetKinds: []string{"Pod"}},
			wantField: "action",
		},
		{
			name:      "empty target kinds",
			input:     PolicyWizardInput{TemplateID: "disallow-privileged", Engine: "kyverno", Name: "test", Action: "Audit", TargetKinds: []string{}},
			wantField: "targetKinds",
		},
		{
			name:  "valid disallow-privileged kyverno",
			input: PolicyWizardInput{TemplateID: "disallow-privileged", Engine: "kyverno", Name: "test-policy", Action: "Enforce", TargetKinds: []string{"Pod"}},
		},
		{
			name:  "valid disallow-privileged gatekeeper",
			input: PolicyWizardInput{TemplateID: "disallow-privileged", Engine: "gatekeeper", Name: "test-policy", Action: "deny", TargetKinds: []string{"Pod"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.input.Validate()
			if tt.wantField == "" {
				if len(errs) > 0 {
					t.Errorf("expected no errors, got %d: %v", len(errs), errs)
				}
				return
			}
			found := false
			for _, e := range errs {
				if e.Field == tt.wantField {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("expected error on field %q, got errors: %v", tt.wantField, errs)
			}
		})
	}
}

func TestPolicyWizardInput_ValidateParams(t *testing.T) {
	tests := []struct {
		name      string
		input     PolicyWizardInput
		wantField string
	}{
		{
			name: "allowed-registries requires registries",
			input: PolicyWizardInput{
				TemplateID: "allowed-registries", Engine: "kyverno", Name: "test", Action: "Enforce",
				TargetKinds: []string{"Pod"},
			},
			wantField: "params.registries",
		},
		{
			name: "allowed-registries empty list",
			input: PolicyWizardInput{
				TemplateID: "allowed-registries", Engine: "kyverno", Name: "test", Action: "Enforce",
				TargetKinds: []string{"Pod"},
				Params:      mustJSON(RegistryParams{Registries: []string{}}),
			},
			wantField: "params.registries",
		},
		{
			name: "require-resource-limits needs at least one",
			input: PolicyWizardInput{
				TemplateID: "require-resource-limits", Engine: "kyverno", Name: "test", Action: "Audit",
				TargetKinds: []string{"Pod"},
				Params:      mustJSON(ResourceLimitParams{RequireCPU: false, RequireMemory: false}),
			},
			wantField: "params",
		},
		{
			name: "require-labels requires labels",
			input: PolicyWizardInput{
				TemplateID: "require-labels", Engine: "kyverno", Name: "test", Action: "Audit",
				TargetKinds: []string{"Pod"},
			},
			wantField: "params.labels",
		},
		{
			name: "restrict-capabilities invalid cap name",
			input: PolicyWizardInput{
				TemplateID: "restrict-capabilities", Engine: "kyverno", Name: "test", Action: "Audit",
				TargetKinds: []string{"Pod"},
				Params:      mustJSON(CapabilityParams{DropAll: true, AllowedAdd: []string{"lowercase"}}),
			},
			wantField: "params.allowedAdd[0]",
		},
		{
			name: "valid allowed-registries",
			input: PolicyWizardInput{
				TemplateID: "allowed-registries", Engine: "kyverno", Name: "test", Action: "Enforce",
				TargetKinds: []string{"Pod"},
				Params:      mustJSON(RegistryParams{Registries: []string{"ghcr.io/", "registry.k8s.io/"}}),
			},
		},
		{
			name: "valid require-labels",
			input: PolicyWizardInput{
				TemplateID: "require-labels", Engine: "kyverno", Name: "test", Action: "Audit",
				TargetKinds: []string{"Pod"},
				Params:      mustJSON(RequireLabelsParams{Labels: []string{"app", "env"}}),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.input.Validate()
			if tt.wantField == "" {
				if len(errs) > 0 {
					t.Errorf("expected no errors, got %d: %v", len(errs), errs)
				}
				return
			}
			found := false
			for _, e := range errs {
				if e.Field == tt.wantField {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("expected error on field %q, got errors: %v", tt.wantField, errs)
			}
		})
	}
}

type kyvernoPolicy struct {
	APIVersion, Kind string
	Metadata         struct {
		Name        string
		Annotations map[string]string
	}
	Spec struct {
		ValidationActions []string
		MatchConstraints  struct{ ResourceRules []map[string][]string }
		MatchConditions   []struct{ Name, Expression string }
		Variables         []struct{ Name, Expression string }
		Validations       []struct{ Message, Expression string }
	}
}

func renderKyverno(t *testing.T, in PolicyWizardInput) (out kyvernoPolicy) {
	t.Helper()
	in.Engine, in.Name = "kyverno", "p"
	if errs := in.Validate(); len(errs) > 0 {
		t.Fatalf("Validate() = %v", errs)
	}
	y, err := in.ToYAML()
	if err != nil {
		t.Fatal(err)
	}
	if err := sigsyaml.Unmarshal([]byte(y), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

const (
	wantPodSpec    = "object.spec.?jobTemplate.?spec.?template.?spec.or(object.spec.?template.?spec).orValue(object.spec)"
	wantOldPodSpec = "oldObject.spec.?jobTemplate.?spec.?template.?spec.or(oldObject.spec.?template.?spec).orValue(oldObject.spec)"
)

// The whole expression is compared: a fragment still matches when the rule
// around it is wrong.
func TestPolicyWizardInput_KyvernoYAML(t *testing.T) {
	tests := []struct {
		name, templateID string
		params           json.RawMessage
		want             string
	}{
		{"privileged", "disallow-privileged", nil,
			"variables.allContainers.all(c, c.?securityContext.?privileged.orValue(false) == false)"},
		{"root", "disallow-root", nil,
			"variables.allContainers.all(c, c.?securityContext.?runAsNonRoot.orValue(variables.podSpec.?securityContext.?runAsNonRoot.orValue(false)) == true)"},
		{"privilege escalation", "disallow-privilege-escalation", nil,
			"variables.allContainers.all(c, c.?securityContext.?allowPrivilegeEscalation.orValue(true) == false)"},
		{"capabilities", "restrict-capabilities", mustJSON(CapabilityParams{DropAll: true, AllowedAdd: []string{"NET_BIND_SERVICE"}}),
			`variables.allContainers.all(c, 'ALL' in c.?securityContext.?capabilities.?drop.orValue([]) && c.?securityContext.?capabilities.?add.orValue([]).all(cap, cap in ["NET_BIND_SERVICE"]))`},
		{"capabilities without drop all", "restrict-capabilities", mustJSON(CapabilityParams{}),
			"variables.allContainers.all(c, c.?securityContext.?capabilities.?add.orValue([]).all(cap, cap in []))"},
		// Without the slash, ghcr.io would also allow ghcr.io.example.com.
		{"registries", "allowed-registries", mustJSON(RegistryParams{Registries: []string{"ghcr.io", "registry.k8s.io/"}}),
			`variables.allContainers.all(c, ["ghcr.io/","registry.k8s.io/"].exists(r, c.image.startsWith(r)))`},
		{"latest tag", "disallow-latest-tag", nil,
			"variables.allContainers.all(c, c.image.matches('[:@][^/]*$') && !c.image.endsWith(':latest'))"},
		{"limits", "require-resource-limits", mustJSON(ResourceLimitParams{RequireCPU: true, RequireMemory: true}),
			"variables.podSpec.containers.all(c, c.?resources.?limits.?cpu.hasValue() && c.?resources.?limits.?memory.hasValue())"},
		{"cpu limit", "require-resource-limits", mustJSON(ResourceLimitParams{RequireCPU: true}),
			"variables.podSpec.containers.all(c, c.?resources.?limits.?cpu.hasValue())"},
		{"memory limit", "require-resource-limits", mustJSON(ResourceLimitParams{RequireMemory: true}),
			"variables.podSpec.containers.all(c, c.?resources.?limits.?memory.hasValue())"},
		{"labels", "require-labels", mustJSON(RequireLabelsParams{Labels: []string{"app.kubernetes.io/name", "owner"}}),
			`["app.kubernetes.io/name","owner"].all(l, object.metadata.?labels[?l].orValue('') != '')`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := renderKyverno(t, PolicyWizardInput{TemplateID: tt.templateID, Action: "Enforce", TargetKinds: []string{"Pod"}, Params: tt.params})
			if p.APIVersion != "policies.kyverno.io/v1" || p.Kind != "ValidatingPolicy" || p.Metadata.Name != "p" {
				t.Errorf("got %s %s %q", p.APIVersion, p.Kind, p.Metadata.Name)
			}
			if sev := p.Metadata.Annotations["policies.kyverno.io/severity"]; sev == "" || sev != policyTemplates[tt.templateID].Severity {
				t.Errorf("severity = %q", sev)
			}
			if !slices.Equal(p.Spec.ValidationActions, []string{"Deny"}) {
				t.Errorf("actions = %v, want Deny", p.Spec.ValidationActions)
			}
			if v := p.Spec.Validations; len(v) != 1 || v[0].Message == "" || v[0].Expression != tt.want {
				t.Errorf("validations = %+v\nwant %s", v, tt.want)
			}
		})
	}
}

func TestPolicyWizardInput_KyvernoMatch(t *testing.T) {
	const controllers = " apps/v1:deployments,statefulsets,daemonsets,replicasets batch/v1:jobs,cronjobs"
	podSpecChanged := "request.operation != 'UPDATE' || " + wantPodSpec + " != " + wantOldPodSpec
	tests := []struct {
		name, templateID string
		params           json.RawMessage
		kinds            []string
		rules, changed   string
	}{
		// Debug containers only ever arrive through pods/ephemeralcontainers.
		// Naming it stops Kyverno 1.17 to 1.19 extending the rule to controllers.
		{"pod", "disallow-privileged", nil, []string{"Pod"}, "/v1:pods,pods/ephemeralcontainers" + controllers, podSpecChanged},
		{"deployment", "disallow-privileged", nil, []string{"Deployment"}, "apps/v1:deployments", podSpecChanged},
		{"pod and deployment", "disallow-privileged", nil, []string{"Pod", "Deployment"}, "/v1:pods,pods/ephemeralcontainers apps/v1:deployments", podSpecChanged},
		{"mixed groups", "disallow-privileged", nil, []string{"CronJob", "Pod", "Deployment", "StatefulSet"},
			"/v1:pods,pods/ephemeralcontainers apps/v1:deployments,statefulsets batch/v1:cronjobs", podSpecChanged},
		// Debug containers cannot have limits or labels of their own.
		{"limits", "require-resource-limits", mustJSON(ResourceLimitParams{RequireCPU: true}), []string{"Pod"}, "/v1:pods" + controllers, podSpecChanged},
		{"labels", "require-labels", mustJSON(RequireLabelsParams{Labels: []string{"owner"}}), []string{"Pod"}, "/v1:pods",
			"request.operation != 'UPDATE' || object.metadata.?labels != oldObject.metadata.?labels"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := renderKyverno(t, PolicyWizardInput{TemplateID: tt.templateID, Action: "Audit", TargetKinds: tt.kinds, Params: tt.params, ExcludedNamespaces: []string{"kube-system"}})
			var rules []string
			for _, r := range p.Spec.MatchConstraints.ResourceRules {
				rules = append(rules, strings.Join(r["apiGroups"], ",")+"/"+strings.Join(r["apiVersions"], ",")+":"+strings.Join(r["resources"], ","))
				if !slices.Equal(r["operations"], []string{"CREATE", "UPDATE"}) {
					t.Errorf("operations = %v", r["operations"])
				}
			}
			if got := strings.Join(rules, " "); got != tt.rules {
				t.Errorf("rules = %s\nwant    %s", got, tt.rules)
			}
			if got := p.Metadata.Annotations["policies.kyverno.io/subject"]; got != strings.Join(tt.kinds, ", ") {
				t.Errorf("subject = %q", got)
			}
			c := p.Spec.MatchConditions
			if len(c) != 2 || c[0].Expression != tt.changed || c[1].Expression != `!(object['metadata']['namespace'] in ["kube-system"])` {
				t.Errorf("matchConditions = %+v\nwant %s", c, tt.changed)
			}
			v := p.Spec.Variables
			if tt.templateID == "require-labels" {
				if v != nil {
					t.Errorf("variables = %+v, want none", v)
				}
			} else if len(v) != 2 || v[0].Expression != wantPodSpec ||
				v[1].Expression != "variables.podSpec.containers + variables.podSpec.?initContainers.orValue([]) + variables.podSpec.?ephemeralContainers.orValue([])" {
				t.Errorf("variables = %+v", v)
			}
		})
	}
}

func TestPolicyWizardInput_GatekeeperYAML(t *testing.T) {
	templates := []struct {
		name   string
		input  PolicyWizardInput
		checks []string
	}{
		{
			name: "disallow-privileged",
			input: PolicyWizardInput{
				TemplateID: "disallow-privileged", Engine: "gatekeeper", Name: "deny-priv",
				Action: "deny", TargetKinds: []string{"Pod"},
				ExcludedNamespaces: []string{"kube-system"},
			},
			checks: []string{
				"kind: ConstraintTemplate",
				"kind: K8sDisallowPrivileged",
				"enforcementAction: deny",
				"---",
				"rego:",
				"kube-system",
			},
		},
		{
			name: "disallow-root",
			input: PolicyWizardInput{
				TemplateID: "disallow-root", Engine: "gatekeeper", Name: "no-root",
				Action: "dryrun", TargetKinds: []string{"Pod"},
			},
			checks: []string{
				"kind: ConstraintTemplate",
				"kind: K8sDisallowRoot",
				"enforcementAction: dryrun",
				"runAsNonRoot",
			},
		},
		{
			name: "restrict-capabilities with params",
			input: PolicyWizardInput{
				TemplateID: "restrict-capabilities", Engine: "gatekeeper", Name: "restrict-caps",
				Action: "deny", TargetKinds: []string{"Pod"},
				Params: mustJSON(CapabilityParams{DropAll: true, AllowedAdd: []string{"NET_BIND_SERVICE"}}),
			},
			checks: []string{
				"kind: ConstraintTemplate",
				"kind: K8sRestrictCapabilities",
				"allowedCapabilities",
				"NET_BIND_SERVICE",
			},
		},
		{
			name: "allowed-registries with params",
			input: PolicyWizardInput{
				TemplateID: "allowed-registries", Engine: "gatekeeper", Name: "allowed-regs",
				Action: "deny", TargetKinds: []string{"Pod"},
				Params: mustJSON(RegistryParams{Registries: []string{"ghcr.io/", "registry.k8s.io/"}}),
			},
			checks: []string{
				"kind: ConstraintTemplate",
				"kind: K8sAllowedRegistries",
				"registries",
				"ghcr.io/",
			},
		},
		{
			name: "disallow-latest-tag",
			input: PolicyWizardInput{
				TemplateID: "disallow-latest-tag", Engine: "gatekeeper", Name: "no-latest",
				Action: "warn", TargetKinds: []string{"Pod"},
			},
			checks: []string{
				"kind: ConstraintTemplate",
				"kind: K8sDisallowLatestTag",
				"enforcementAction: warn",
			},
		},
		{
			name: "require-resource-limits",
			input: PolicyWizardInput{
				TemplateID: "require-resource-limits", Engine: "gatekeeper", Name: "req-limits",
				Action: "deny", TargetKinds: []string{"Pod"},
				Params: mustJSON(ResourceLimitParams{RequireCPU: true, RequireMemory: true}),
			},
			checks: []string{
				"kind: ConstraintTemplate",
				"kind: K8sRequireResourceLimits",
				"requireCpu: true",
				"requireMemory: true",
			},
		},
		{
			name: "require-labels",
			input: PolicyWizardInput{
				TemplateID: "require-labels", Engine: "gatekeeper", Name: "req-labels",
				Action: "deny", TargetKinds: []string{"Pod", "Deployment"},
				Params: mustJSON(RequireLabelsParams{Labels: []string{"app", "env"}}),
			},
			checks: []string{
				"kind: ConstraintTemplate",
				"kind: K8sRequireLabels",
				"- app",
				"- env",
			},
		},
		{
			name: "disallow-privilege-escalation",
			input: PolicyWizardInput{
				TemplateID: "disallow-privilege-escalation", Engine: "gatekeeper", Name: "no-escal",
				Action: "deny", TargetKinds: []string{"Pod"},
			},
			checks: []string{
				"kind: ConstraintTemplate",
				"kind: K8sDisallowPrivilegeEscalation",
				"allowPrivilegeEscalation",
			},
		},
	}

	for _, tt := range templates {
		t.Run(tt.name, func(t *testing.T) {
			yaml, err := tt.input.ToYAML()
			if err != nil {
				t.Fatalf("ToYAML() error: %v", err)
			}
			for _, check := range tt.checks {
				if !strings.Contains(yaml, check) {
					t.Errorf("YAML missing %q:\n%s", check, yaml)
				}
			}
		})
	}
}

// mustJSON marshals v to json.RawMessage, panicking on error.
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
