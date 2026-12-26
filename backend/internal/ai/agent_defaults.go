package ai

import (
	"context"
	"slices"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// A default must have a common live-object pin and the required read in
// every allow rule. Denies, audience, expiry, model and Kubernetes access
// remain caller-specific and are checked by Eligible at listing and launch.
func supportsDefault(g contract.ExportGrant, a contract.Assignment, purpose string, config *contract.AgentConfig) bool {
	first := slices.IndexFunc(g.Rules, func(r contract.Policy) bool { return r.Effect == "allow" })
	if first < 0 {
		return false
	}
	scope := g.Rules[first]
	level := 3
	for _, rule := range slices.Concat(g.Rules[first:], a.Rules) {
		if rule.Effect != "allow" {
			continue
		}
		if rule.Profile != scope.Profile {
			return false
		}
		if rule.MaxLevel == nil {
			level = min(level, 1)
		} else {
			level = min(level, *rule.MaxLevel)
		}
		scope.Fields = intersect(scope.Fields, rule.Fields)
		scope.Tools = intersect(scope.Tools, rule.Tools)
		scope.Targets = intersect(scope.Targets, rule.Targets)
	}
	if seed, ok := contract.BuiltinAgent(a.AgentID); ok {
		config = &seed.Config
	} else if !validUUID(a.AgentID) {
		return false
	} else if config != nil {
		if config.RouteID != g.RouteID || config.RouteRev != g.RouteRev || config.Model != a.Model || config.Profile != scope.Profile {
			return false
		}
		scope.Fields = intersect(scope.Fields, config.Fields)
		scope.Targets = slices.DeleteFunc(scope.Targets, func(raw string) bool {
			t, ok := parseTarget(raw)
			return !ok || !slices.Contains(config.Namespaces, t.namespace)
		})
	}
	if config != nil {
		level = min(level, config.MaxLevel)
		scope.Tools = intersect(scope.Tools, agentToolIDs(*config))
	}
	if level < 1 || !subset([]string{"prompt", "instructions", "output"}, scope.Fields) {
		return false
	}
	allows := func(tool, field string) bool {
		return slices.Contains(scope.Tools, tool) && slices.Contains(scope.Fields, field)
	}
	return slices.ContainsFunc(scope.Targets, func(raw string) bool {
		_, _, _, uid, kind := NativeTarget(raw)
		if uid == "absent" || kind == "" {
			return false
		}
		switch purpose {
		case "general":
			return true
		case "workload":
			return (kind == "Pod" || kind == "Deployment") && (a.AgentID == "sre" || validUUID(a.AgentID)) && allows("dependency-graph", "graph")
		case "explain-selection":
			return kind == "Pod" && scope.Profile != "restricted" && allows("logs", "logs")
		case "review-change":
			return level >= 2 && (kind == "Service" || kind == "Deployment") && (allows("metadata", "metadata") || kind == "Deployment" && allows("deployment-status", "status"))
		case "metadata":
			return kind != "Deployment" && kind != "Pod" && AnalysisTarget("metadata", raw) && allows("metadata", "metadata")
		case "connectivity", "network-policy", "volume":
			return InfrastructureTool(kind) == purpose && allows(purpose, "check")
		}
		return IsAnalysisTool(purpose) && AnalysisTarget(purpose, raw) && allows(purpose, "check")
	})
}

// CheckAgentDefaults validates only new or retargeted selections. An agent
// disabled after selection must not block unrelated revocations or retries.
func (s *Service) CheckAgentDefaults(ctx context.Context, p contract.PolicySet) error {
	var current *contract.PolicySet
	for _, g := range p.Grants {
		for _, a := range g.Assignments {
			if len(a.DefaultFor) == 0 {
				continue
			}
			if current == nil {
				live, err := s.Store.Policies(ctx, p.ClusterID)
				if err != nil {
					return err
				}
				if live.Revision != p.Revision {
					// PutPolicies handles conflicts and identical operation retries.
					return nil
				}
				current = &live
			}
			unchanged := slices.ContainsFunc(current.Grants, func(old contract.ExportGrant) bool {
				prior, ok := selectAssignment(old, a.ID)
				return ok && old.ID == g.ID && old.RouteID == g.RouteID && old.RouteRev == g.RouteRev &&
					prior.AgentID == a.AgentID && prior.AgentRev == a.AgentRev && prior.Model == a.Model &&
					(!a.AutoReadWorkload || prior.AutoReadWorkload) && subset(a.DefaultFor, prior.DefaultFor)
			})
			if unchanged {
				continue
			}
			agent, err := s.Agents.Pinned(ctx, a.AgentID, a.AgentRev)
			if err != nil {
				return contract.ErrDispatchDenied
			}
			c := agent.Config
			if _, builtin := contract.BuiltinAgent(a.AgentID); !builtin &&
				(c.ClusterID != p.ClusterID || c.BindingID != p.BindingID || s.Agents.ValidateConfig(c) != nil) {
				return contract.ErrDispatchDenied
			}
			for _, purpose := range a.DefaultFor {
				if !supportsDefault(g, a, purpose, &c) {
					return contract.ErrDispatchDenied
				}
			}
		}
	}
	return nil
}
