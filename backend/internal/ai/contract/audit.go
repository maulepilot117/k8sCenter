package contract

import (
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// AuditEntry is a closed set of metadata, never a request, response, log,
// credential, or provider error. The store assigns ID and OccurredAt.
type AuditEntry struct {
	ID           string    `json:"id"`
	AttemptID    string    `json:"attemptId"`
	OperationID  string    `json:"operationId"`
	ActorID      string    `json:"actorId"`
	ApproverID   string    `json:"approverId,omitempty"`
	ClusterID    string    `json:"clusterId,omitempty"`
	BindingID    string    `json:"bindingId,omitempty"`
	Action       string    `json:"action"`
	Phase        string    `json:"phase"`
	Verdict      string    `json:"verdict,omitempty"`
	Outcome      string    `json:"outcome,omitempty"`
	AgentID      string    `json:"agentId,omitempty"`
	AgentRev     int64     `json:"agentRev,omitempty"`
	RouteID      string    `json:"routeId,omitempty"`
	RouteRev     int64     `json:"routeRev,omitempty"`
	Model        string    `json:"model,omitempty"`
	PolicyRev    int64     `json:"policyRev,omitempty"`
	Tool         string    `json:"tool,omitempty"`
	Target       string    `json:"target,omitempty"`
	InputTokens  int64     `json:"inputTokens"`
	OutputTokens int64     `json:"outputTokens"`
	OccurredAt   time.Time `json:"occurredAt"`
}

func ValidAuditAction(action string) bool {
	switch action {
	case "remediation.simulate":
		return true
	case "workflow.read", "workflow.publish", "workflow.test", "workflow.disable", "workflow.start", "workflow.control", "workflow.preview", "workflow.invoke":
		return true
	case "mcp.review", "mcp.read", "mcp.disable", "mcp.credential", "mcp.preview", "mcp.invoke", "mcp.quarantine":
		return true
	case "knowledge.read", "knowledge.write":
		return true
	case "operations.pause", "operations.resume", "monitor.write", "monitor.read", "monitor.trigger", "monitor.approve":
		return true
	case "dispatch", "policy.replace", "eligibility.check", "retention.update", "plan.preview", "plan.approve", "plan.execute",
		"connection.create", "connection.update", "connection.revoke", "connection.test", "budget.create",
		"consent.approve", "probe.approve", "investigation.stop",
		"investigation.create", "investigation.message", "investigation.handoff", "investigation.delete",
		"agent.draft", "agent.clone", "agent.test", "agent.publish", "agent.disable", "agent.rollback", "agent.model.import":
		return true
	}
	return false
}

func (e AuditEntry) Validate() error {
	invalid := errors.New("invalid AI audit metadata")
	for _, raw := range []string{e.AttemptID, e.OperationID} {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil || id.String() != raw {
			return invalid
		}
	}
	if !ValidAuditAction(e.Action) || e.ActorID == "" || e.InputTokens < 0 || e.OutputTokens < 0 || e.PolicyRev < 0 || e.AgentRev < 0 || e.RouteRev < 0 {
		return invalid
	}
	for _, s := range []string{e.ActorID, e.ApproverID, e.ClusterID, e.BindingID, e.AgentID, e.RouteID, e.Model, e.Tool, e.Target} {
		if len(s) > 1024 || strings.TrimSpace(s) != s || strings.IndexFunc(s, unicode.IsControl) >= 0 {
			return invalid
		}
	}
	if e.Verdict != "" && e.Verdict != "allow" && e.Verdict != "deny" {
		return invalid
	}
	switch e.Phase {
	case "attempt":
		if e.Outcome != "" {
			return invalid
		}
	case "outcome":
		switch e.Outcome {
		case "success", "failure", "denied", "conflict", "uncertain":
		default:
			return invalid
		}
	default:
		return invalid
	}
	return nil
}

type AuditFilter struct {
	ActorID, Action, ClusterID, OperationID string
	Since, Before                           time.Time
	Limit                                   int
}

type Retention struct {
	Days     int   `json:"days"`
	Revision int64 `json:"revision"`
}
