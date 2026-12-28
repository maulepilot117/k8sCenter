package contract

import (
	"encoding/json"
	"strings"
	"time"
)

// WorkloadConstraints are administrator-authored limits on a specific grant.
// They never come from a preview request or a model.
type WorkloadConstraints struct {
	Namespace      string   `json:"namespace"`
	Deployment     string   `json:"deployment"`
	Service        string   `json:"service,omitempty"`
	ServiceAccount string   `json:"serviceAccount"`
	Images         []string `json:"images"`
	MaxReplicas    int32    `json:"maxReplicas"`
	MaxCPUMillis   int64    `json:"maxCpuMillis"`
	MaxMemoryBytes int64    `json:"maxMemoryBytes"`
	Ports          []int32  `json:"ports"`
}

// Plan is the encrypted server record. Use a separate DTO for the human review.
type Plan struct {
	ConversationJobID    string `json:",omitempty"`
	ConversationRevision int64  `json:",omitempty"`

	ID               string
	OperationID      string
	Initiator        string
	GrantID          string
	Digest           string
	Revision         int64
	Scope            Scope
	CreatedAt        time.Time
	ExpiresAt        time.Time
	Items            []PlanItem
	Advisory         bool
	ApprovalEligible bool
	Predictions      []string
	Observations     []string
}

type ScaleChange struct {
	Current int32 `json:"current"`
	Desired int32 `json:"desired"`
}

type PlanItem struct {
	Scale           *ScaleChange    `json:"scale,omitempty"`
	OperationID     string          `json:"operationId,omitempty"`
	Verb            string          `json:"verb"`
	Target          string          `json:"target"`
	UID             string          `json:"uid,omitempty"`
	ResourceVersion string          `json:"resourceVersion,omitempty"`
	ExpectedAbsence bool            `json:"expectedAbsence"`
	Ownership       string          `json:"ownership"`
	Request         json.RawMessage `json:"request"`
	DryRun          json.RawMessage `json:"dryRun,omitempty"`
	Diff            json.RawMessage `json:"diff"`
	Risks           []string        `json:"risks"`
}

// ForComparison excludes only server-generated operation IDs and ephemeral
// addresses allocated during a Service create. The authenticated snapshot
// retains the original addresses for display. Updates pin the live IPs.
func (i PlanItem) ForComparison() PlanItem {
	i.OperationID = ""
	if i.ExpectedAbsence && i.Verb == "create" && strings.HasPrefix(i.Target, "core/v1/services/") {
		i.DryRun = withoutAllocatedIPs(i.DryRun)
		i.Diff = withoutAllocatedIPs(i.Diff)
	}
	return i
}

func withoutAllocatedIPs(data json.RawMessage) json.RawMessage {
	var obj, spec map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil || json.Unmarshal(obj["spec"], &spec) != nil {
		return data
	}
	delete(spec, "clusterIP")
	delete(spec, "clusterIPs")
	// All remaining raw values came from the decoder above.
	obj["spec"], _ = json.Marshal(spec)
	out, _ := json.Marshal(obj)
	return out
}
