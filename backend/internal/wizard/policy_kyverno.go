package wizard

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	sigsyaml "sigs.k8s.io/yaml"
)

// toKyvernoYAML generates a Kyverno ValidatingPolicy YAML document. It needs
// Kyverno 1.17 or later; 1.20 no longer accepts the ClusterPolicy it replaces.
func (p *PolicyWizardInput) toKyvernoYAML() (string, error) {
	tmpl := policyTemplates[p.TemplateID]

	description := p.Description
	if description == "" {
		description = tmpl.Description
	}

	action := p.Action
	if action == "Enforce" {
		action = "Deny"
	}

	match, checked := *p, "object.metadata.?labels"
	if p.TemplateID != "require-labels" {
		checked = "object.spec.?jobTemplate.?spec.?template.?spec.or(object.spec.?template.?spec).orValue(object.spec)"
		if slices.Equal(p.TargetKinds, []string{"Pod"}) {
			// Kyverno extends a rule for pods alone to the controllers that create
			// them, but 1.17 to 1.19 stop once it names a subresource as well.
			match.TargetKinds = []string{"Pod", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"}
		}
	}

	var rules []map[string]any
	for _, m := range match.kindsByAPIGroup() {
		var resources []string
		for _, kind := range m["kinds"].([]string) {
			resources = append(resources, strings.ToLower(kind)+"s")
			// Debug containers are only ever added through this subresource. They
			// cannot have limits or labels of their own.
			if kind == "Pod" && p.TemplateID != "require-labels" && p.TemplateID != "require-resource-limits" {
				resources = append(resources, "pods/ephemeralcontainers")
			}
		}
		rules = append(rules, map[string]any{
			"apiGroups":   m["apiGroups"],
			"apiVersions": []string{"v1"},
			"operations":  []string{"CREATE", "UPDATE"},
			"resources":   resources,
		})
	}

	// Leave an update alone unless it changes what the policy checks. Otherwise
	// Enforce would freeze workloads that already violate it: no relabelling, no
	// restart, and a Job could not finish.
	conditions := []map[string]any{{
		"name":       "checked-part-changed",
		"expression": fmt.Sprintf("request.operation != 'UPDATE' || %s != %s", checked, strings.ReplaceAll(checked, "object.", "oldObject.")),
	}}
	if len(p.ExcludedNamespaces) > 0 {
		// Not object.metadata: Kyverno 1.17 rewrites that to the pod template for
		// controllers, which has no namespace, and then skips them silently.
		conditions = append(conditions, map[string]any{
			"name":       "exclude-namespaces",
			"expression": fmt.Sprintf("!(object['metadata']['namespace'] in %s)", celList(p.ExcludedNamespaces)),
		})
	}

	message, expression := p.kyvernoValidation()
	spec := map[string]any{
		"validationActions": []string{action},
		"matchConstraints":  map[string]any{"resourceRules": rules},
		"matchConditions":   conditions,
		"validations":       []map[string]any{{"message": message, "expression": expression}},
	}
	if p.TemplateID != "require-labels" {
		spec["variables"] = []map[string]any{
			{"name": "podSpec", "expression": checked},
			{"name": "allContainers", "expression": "variables.podSpec.containers + variables.podSpec.?initContainers.orValue([]) + variables.podSpec.?ephemeralContainers.orValue([])"},
		}
	}

	policy := map[string]any{
		"apiVersion": "policies.kyverno.io/v1",
		"kind":       "ValidatingPolicy",
		"metadata": map[string]any{
			"name": p.Name,
			"annotations": map[string]any{
				"policies.kyverno.io/title":       tmpl.Name,
				"policies.kyverno.io/category":    tmpl.Category,
				"policies.kyverno.io/severity":    tmpl.Severity,
				"policies.kyverno.io/subject":     strings.Join(p.TargetKinds, ", "),
				"policies.kyverno.io/description": description,
			},
		},
		"spec": spec,
	}

	yamlBytes, err := sigsyaml.Marshal(policy)
	if err != nil {
		return "", fmt.Errorf("marshal kyverno policy: %w", err)
	}
	return string(yamlBytes), nil
}

// kyvernoValidation returns the message and the CEL expression a resource must
// satisfy for the template.
func (p *PolicyWizardInput) kyvernoValidation() (message, expression string) {
	allContainers := func(check string) string {
		return fmt.Sprintf("variables.allContainers.all(c, %s)", check)
	}

	switch p.TemplateID {
	case "disallow-privileged":
		return "Privileged containers are not allowed.",
			allContainers("c.?securityContext.?privileged.orValue(false) == false")

	case "disallow-root":
		return "Containers must run as non-root. Set runAsNonRoot to true.",
			allContainers("c.?securityContext.?runAsNonRoot.orValue(variables.podSpec.?securityContext.?runAsNonRoot.orValue(false)) == true")

	case "disallow-privilege-escalation":
		return "Privilege escalation is not allowed. Set allowPrivilegeEscalation to false.",
			allContainers("c.?securityContext.?allowPrivilegeEscalation.orValue(true) == false")

	case "restrict-capabilities":
		params := p.parseCapabilityParams()
		check := fmt.Sprintf("c.?securityContext.?capabilities.?add.orValue([]).all(cap, cap in %s)", celList(params.AllowedAdd))
		if params.DropAll {
			check = "'ALL' in c.?securityContext.?capabilities.?drop.orValue([]) && " + check
		}
		msg := "Capabilities must be restricted."
		if len(params.AllowedAdd) > 0 {
			msg = fmt.Sprintf("Capabilities must be restricted. Only allowed additions: %s.", strings.Join(params.AllowedAdd, ", "))
		}
		return msg, allContainers(check)

	case "allowed-registries":
		prefixes := p.parseRegistryParams().Registries
		for i, reg := range prefixes {
			prefixes[i] = strings.TrimSuffix(reg, "/") + "/"
		}
		return "Images must come from an allowed registry.",
			allContainers(celList(prefixes) + ".exists(r, c.image.startsWith(r))")

	case "disallow-latest-tag":
		// A colon before the last slash is a registry port, not a tag.
		return "Images must have an explicit tag; ':latest' is not allowed.",
			allContainers("c.image.matches('[:@][^/]*$') && !c.image.endsWith(':latest')")

	case "require-resource-limits":
		params := p.parseResourceLimitParams()
		var checks []string
		if params.RequireCPU {
			checks = append(checks, "c.?resources.?limits.?cpu.hasValue()")
		}
		if params.RequireMemory {
			checks = append(checks, "c.?resources.?limits.?memory.hasValue()")
		}
		return "CPU and memory resource limits are required.",
			fmt.Sprintf("variables.podSpec.containers.all(c, %s)", strings.Join(checks, " && "))

	case "require-labels":
		labels := p.parseRequireLabelsParams().Labels
		return fmt.Sprintf("Resources must have the following labels: %s.", strings.Join(labels, ", ")),
			celList(labels) + ".all(l, object.metadata.?labels[?l].orValue('') != '')"

	default:
		return "", ""
	}
}

// celList renders values as a CEL list. A JSON string is a valid CEL string.
func celList(values []string) string {
	b, _ := json.Marshal(append([]string{}, values...))
	return string(b)
}
