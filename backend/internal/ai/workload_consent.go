package ai

import (
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"slices"
)

// This permission is explicit per assignment. A wider rule, even one
// narrowed by another rule, must not silently inherit unattended exports.
func allowsAutomaticWorkload(g contract.ExportGrant, a contract.Assignment) bool {
	if !slices.Contains(a.DefaultFor, "workload") || g.Workload != nil {
		return false
	}
	allowed := false
	for _, rule := range slices.Concat(g.Rules, a.Rules) {
		if rule.Effect == "deny" {
			continue
		}
		if rule.Effect != "allow" || rule.Profile != "restricted" || rule.MaxLevel != nil && *rule.MaxLevel != 1 ||
			!workloadOnly(rule.Tools, rule.Fields) {
			return false
		}
		allowed = true
	}
	return allowed
}

func workloadOnly(tools, fields []string) bool {
	return slices.Contains(tools, "dependency-graph") && slices.Contains(fields, "graph") &&
		subset(tools, []string{"dependency-graph", "deployment-status"}) &&
		subset(fields, []string{"prompt", "instructions", "output", "graph", "status"})
}

// Check the actual narrowed envelope too. Workspace chat, attached memories,
// handoffs, changes, and other contextual actions retain ordinary consent.
func automaticWorkload(d contract.Decision, q contract.Scope) bool {
	if !d.Allowed || !d.AutoReadWorkload || d.Level != 1 || q.AssignmentID == "" || q.Intent != "investigate" ||
		q.Profile != "restricted" || !slices.Contains(q.Targets, q.ContextTarget) || !workloadOnly(q.Tools, q.Fields) {
		return false
	}
	_, _, _, uid, kind := NativeTarget(q.ContextTarget)
	return uid != "" && uid != "absent" && (kind == "Deployment" || kind == "Pod")
}
