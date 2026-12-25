package remediation

import "context"

// Permit is a reviewed, single-use authorization for one disposable Deployment.
// Only the trusted installation authority may supply it. Neither a monitor's
// read delegation nor a saved simulation is a permit.
type Permit struct {
	Rule                                                     Rule
	OperationID, ClusterID, Generation, BindingID, MonitorID string
	OwnerID, ReviewerID, ReviewID                            string
	MonitorRevision                                          int64
	Level                                                    int
	Approved, Disposable                                     bool
}

// Sample includes the Deployment generation, distinct from the cluster's.
type Sample struct {
	ObservationID string
	Observation   Observation
	Generation    int64
}

// Target applies at most one conditional scale change inside a fresh receipt.
// Scale must check authorization before the final ownership read and call
// the single-use fence immediately before the mutation.
// Healthy returns false without error only while a known rollout progresses.
type Target interface {
	Observe(context.Context, Permit, string) (Sample, error)
	Scale(ctx context.Context, p Permit, sample Sample, replicas int, check, fence func(context.Context) error) error
	Healthy(context.Context, Permit, Sample, int) (bool, error)
}

// Status contains only fixed codes and an operation identifier.
type Status struct {
	State       string `json:"state"`
	Reason      string `json:"reason,omitempty"`
	OperationID string `json:"operationId,omitempty"`
}

// Config is constructed by trusted code, never decoded from a request.
// Authorize must independently resolve the live rule and observation each
// time. Record must commit the intent before Scale and persist terminal state.
// A stopped or spent permit must never be reissued, including after restart.
type Config struct {
	Enabled   bool
	Permit    Permit
	Authorize func(context.Context, string, string) (Permit, error)
	Work      func(context.Context) (context.Context, context.CancelFunc, error)
	Target    Target
	Record    func(context.Context, Status) error
	Notify    func(context.Context, Status) error
}
