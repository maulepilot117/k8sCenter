package contract

import (
	"encoding/json"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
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

func (c WorkloadConstraints) Valid() bool {
	if len(validation.IsDNS1123Label(c.Namespace)) != 0 || len(validation.IsDNS1123Label(c.Deployment)) != 0 ||
		c.Service != "" && len(validation.IsDNS1035Label(c.Service)) != 0 ||
		len(validation.IsDNS1123Subdomain(c.ServiceAccount)) != 0 ||
		c.MaxReplicas < 1 || c.MaxCPUMillis < 1 || c.MaxMemoryBytes < 1 ||
		len(c.Images) == 0 || len(c.Images) > 64 || len(c.Ports) == 0 || len(c.Ports) > 64 {
		return false
	}
	for _, img := range c.Images {
		if img == "" || len(img) > 512 || strings.ContainsAny(img, " *?\r\n\t") {
			return false
		}
	}
	for _, port := range c.Ports {
		if port < 1 || port > 65535 {
			return false
		}
	}
	return true
}

// Plan is the encrypted server record. Use a separate DTO for the human review.
type Plan struct {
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

type PlanItem struct {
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
