package contract

import (
	"slices"
	"strings"

	"github.com/google/uuid"
)

// ReadSelectors defines the exact server-owned envelope shared by the runtime
// and durable queue. Kubernetes pin syntax and live RBAC are checked separately.
func ReadSelectors(intent, raw string) (Scope, bool) {
	q := Scope{Intent: intent, ContextTarget: raw, AgentRev: 1, Profile: "restricted", MaxBytes: 1 << 20, Fields: []string{"prompt", "instructions", "output"}}
	if intent == "chat" {
		q.AgentID = "general"
		return q, raw == ""
	}
	p := strings.Split(raw, "/")
	if intent != "investigate" || len(p) != 6 || p[3] == "" || p[4] == "" || p[5] == "" || p[5] == "absent" {
		return Scope{}, false
	}
	q.AgentID = "sre"
	q.Namespaces = []string{p[3]}
	q.Targets = []string{raw}
	q.Tools = []string{"metadata", "events"}
	q.Fields = append(q.Fields, "metadata", "event")
	switch strings.Join(p[:3], "/") {
	case "apps/v1/deployments":
		q.Tools = append(q.Tools, "deployment-status")
		q.Fields = append(q.Fields, "status")
		fallthrough
	case "core/v1/pods":
		q.Tools = append(q.Tools, "dependency-graph")
		q.Fields = append(q.Fields, "graph")
	case "core/v1/persistentvolumeclaims", "core/v1/services", "core/v1/configmaps", "apps/v1/replicasets", "apps/v1/statefulsets", "apps/v1/daemonsets", "batch/v1/jobs", "batch/v1/cronjobs", "networking.k8s.io/v1/networkpolicies", "discovery.k8s.io/v1/endpointslices":
	default:
		return Scope{}, false
	}
	return q, true
}

func canonicalReadID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id != uuid.Nil && id.String() == raw
}

// ModelRead checks shape only. The caller must also verify current access,
// pinned agent generation, destination and the registered cluster.
func (s Scope) ModelRead() bool {
	q, ok := ReadSelectors(s.Intent, s.ContextTarget)
	return ok && canonicalReadID(s.AccessID) && s.AccessRev > 0 && s.AssignmentID == "" &&
		s.ReadPrincipal != "" && strings.TrimSpace(s.ReadPrincipal) == s.ReadPrincipal && s.LogUntil.IsZero() &&
		s.AgentID == q.AgentID && s.AgentRev == q.AgentRev && s.Profile == q.Profile && s.MaxBytes > 0 && s.MaxBytes <= q.MaxBytes &&
		slices.Equal(s.Namespaces, q.Namespaces) && slices.Equal(s.Targets, q.Targets) && slices.Equal(s.Tools, q.Tools) && slices.Equal(s.Fields, q.Fields)
}

// MatchesRead binds an audience-checked selection to its original payer and
// policy revision. Governed choices still require the legacy grant path.
func (a ModelAccess) MatchesRead(s Scope) bool {
	return !a.Governed && canonicalReadID(a.PolicyID) && a.ID == s.AccessID && a.Revision == s.AccessRev &&
		a.ClusterID == s.ClusterID && a.Generation == s.Generation && a.BindingID == s.BindingID && a.PolicyRev == s.PolicyRev &&
		a.Model == s.Model && a.RouteID == s.RouteID && a.RouteRev == s.RouteRev &&
		(a.DataScope == ModelSummaries || s.Intent == "chat" && a.DataScope == ModelChat)
}

// ModelRead approvals are issued internally per attempt and never authorize
// a monitor, probe, handoff or change.
func (c Consent) ModelRead() bool {
	return c.Purpose == "investigation" && c.GrantID == "" && c.Automatic && c.Strict &&
		canonicalReadID(c.Scope.InvestigationID) && canonicalReadID(c.Scope.AgentPin) && c.Scope.ModelRead()
}
