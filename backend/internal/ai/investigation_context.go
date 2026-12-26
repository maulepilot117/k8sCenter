package ai

import (
	"regexp"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func (in InvestigationInput) contextual() bool {
	return in.Intent != "" || in.Generation != "" || in.Since != "" || in.Until != ""
}

// ParseLogTimestamp rejects excess fractional digits. time.Parse silently
// truncates them, potentially admitting a line past the reviewed endpoint.
func ParseLogTimestamp(raw string) (time.Time, bool) {
	if !logTimestamp.MatchString(raw) {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	return t.UTC(), err == nil
}

var logTimestamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

// Contextual actions can only narrow the live grant. Bind that subset to
// the job, run pin and consent before collecting any evidence.
func contextualScope(q contract.Scope, in InvestigationInput, level int, now time.Time, defaults ...string) (contract.Scope, error) {
	deny := func() (contract.Scope, error) { return contract.Scope{}, contract.ErrDispatchDenied }
	_, ns, _, _, kind := NativeTarget(in.Target)
	if kind == "" || in.Generation == "" || in.Generation != q.Generation ||
		!slices.Contains(q.Namespaces, ns) || !slices.Contains(q.Targets, in.Target) || !slices.Contains(q.Tools, in.Tool) ||
		in.Intent != "explain-selection" && (in.Since != "" || in.Until != "") {
		return deny()
	}
	targets := []string{in.Target}
	field := "metadata"
	switch in.Intent {
	case "investigate":
		if IsAnalysisTool(in.Tool) {
			if !AnalysisTarget(in.Tool, in.Target) {
				return deny()
			}
			field = "check"
		} else if kind == "Pod" && q.AgentID == "cost-optimization" && in.Tool == "metrics" {
			field = "metrics"
		} else if kind == "Deployment" || kind == "Pod" {
			// Only the selected assignment's explicit workload designation
			// admits a custom graph agent. Other built-ins retain their roles.
			custom := validUUID(q.AgentID) && validUUID(q.AssignmentID) && slices.Contains(defaults, "workload")
			if (q.AgentID != "sre" && !custom) || in.Tool != "dependency-graph" {
				return deny()
			}
			field = "graph"
			// The collector verifies controller UIDs before counting any edge.
			for _, raw := range q.Targets {
				_, namespace, _, _, child := NativeTarget(raw)
				if namespace == ns && (child == "ReplicaSet" || kind == "Deployment" && child == "Pod") {
					targets = append(targets, raw)
				}
			}
		} else if in.Tool != "" && in.Tool == InfrastructureTool(kind) {
			field = "check"
		} else if in.Tool != "metadata" {
			return deny()
		}
	case "review-change":
		if level < 2 || (kind != "Deployment" && kind != "Service") {
			return deny()
		}
		if in.Tool == "deployment-status" && kind == "Deployment" {
			field = "status"
		} else if in.Tool != "metadata" {
			return deny()
		}
	case "explain-selection":
		start, startOK := ParseLogTimestamp(in.Since)
		end, endOK := ParseLogTimestamp(in.Until)
		if kind != "Pod" || in.Tool != "logs" || (q.Profile != "balanced" && q.Profile != "extended") ||
			!startOK || !endOK || start.Before(q.Since) || end.Before(start) || end.After(now) || end.After(q.Until) {
			return deny()
		}
		q.Since, q.LogUntil = start, end
		field = "logs"
	default:
		return deny()
	}
	fields := []string{"prompt", "instructions", "output", field}
	tools := []string{in.Tool}
	// Counts alone do not distinguish a stalled rollout from a healthy one.
	// Include health only when both permissions survived grant intersection.
	if field == "graph" && kind == "Deployment" && slices.Contains(q.Tools, "deployment-status") && slices.Contains(q.Fields, "status") {
		tools = append(tools, "deployment-status")
		fields = append(fields, "status")
	}
	if !subset(fields, q.Fields) {
		return deny()
	}
	q.Intent, q.ContextTarget = in.Intent, in.Target
	q.Namespaces, q.Targets = []string{ns}, targets
	q.Tools, q.Fields = tools, fields
	return q, nil
}
