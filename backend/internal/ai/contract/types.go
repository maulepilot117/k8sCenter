// Package contract contains the wire records shared by AI services and storage.
package contract

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
)

var ErrConflict = errors.New("AI policy revision or registration changed")

const (
	LeaseDuration     = 30 * time.Second
	HeartbeatInterval = 10 * time.Second
)

var (
	ErrNoJob      = errors.New("no eligible AI job")
	ErrQueueFull  = errors.New("AI queue at capacity")
	ErrLeaseLost  = errors.New("AI job lease expired or reassigned")
	ErrInvalidJob = errors.New("invalid AI job or transition")
)

// Job is backend-only. Scope and InputRef are encrypted together at rest.
// A worker receives a lease, never this record or the authority to dispatch.
type Job struct {
	ID, Pool, Status string
	Scope            Scope
	Deadline         time.Time
	InputRef         string
	DedupKey         string
}

type Lease struct {
	JobID     string    `json:"jobId"`
	WorkerID  string    `json:"workerId"`
	Epoch     int64     `json:"epoch"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// WorkerGrant is private to the mTLS channel. Its token is valid only for
// this certificate, pool and lease, and never authorizes provider egress.
type WorkerGrant struct {
	Lease Lease  `json:"lease"`
	Pool  string `json:"pool"`
	Token string `json:"token"`
}

type WorkerRequest struct {
	// WorkerID is a self-reported pod UID for lease correlation only. The
	// client certificate authenticates the pool, never an individual pod.
	WorkerID string       `json:"workerId"`
	Pool     string       `json:"pool"`
	Grant    *WorkerGrant `json:"grant,omitempty"`
	Event    *Event       `json:"event,omitempty"`
	Status   string       `json:"status,omitempty"`
}

type WorkerResponse struct {
	Grant    *WorkerGrant `json:"grant,omitempty"`
	Action   string       `json:"action,omitempty"`
	Sequence int64        `json:"sequence,omitempty"`
}

// Event carries filtered content. The store assigns Sequence during append.
type Event struct {
	JobID       string   `json:"jobId"`
	Sequence    int64    `json:"sequence"`
	Kind        string   `json:"kind"`
	EvidenceIDs []string `json:"evidenceIds,omitempty"`
	Payload     []byte   `json:"payload,omitempty"`
}

var (
	ErrBudgetExceeded = errors.New("AI budget unavailable or exhausted")
	ErrInvalidUsage   = errors.New("invalid AI usage")
)

// Request carries projected content only. Scope is used for local checks
// and must never be serialized into the provider request.
type Request struct {
	Scope           Scope           `json:"-"`
	Messages        []Message       `json:"messages"`
	EvidenceIDs     []string        `json:"evidenceIds,omitempty"`
	Tools           []ToolSchema    `json:"tools,omitempty"`
	MaxOutputTokens int64           `json:"maxOutputTokens"`
	ResponseSchema  json.RawMessage `json:"responseSchema,omitempty"`
}

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type ToolSchema struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}
type ToolProposal struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}
type Delta struct {
	Kind       string        `json:"kind"`
	Text       string        `json:"text,omitempty"`
	EvidenceID string        `json:"evidenceId,omitempty"`
	Proposal   *ToolProposal `json:"proposal,omitempty"`
	Usage      *Usage        `json:"usage,omitempty"`
}

// Usage counts one attempt. Bytes measures the serialized request body.
// A zero amount is confirmed only when its corresponding flag is true.
type Usage struct {
	Bytes        int64  `json:"bytes"`
	BytesKnown   bool   `json:"bytesKnown"`
	InputTokens  int64  `json:"inputTokens"`
	InputKnown   bool   `json:"inputKnown"`
	OutputTokens int64  `json:"outputTokens"`
	OutputKnown  bool   `json:"outputKnown"`
	CostMicros   int64  `json:"costMicros"`
	CostKnown    bool   `json:"costKnown"`
	Currency     string `json:"currency,omitempty"`
}

func (u Usage) Valid() bool {
	if u.Bytes < 0 || u.InputTokens < 0 || u.OutputTokens < 0 || u.InputTokens > math.MaxInt64-u.OutputTokens || u.CostMicros < 0 ||
		(!u.BytesKnown && u.Bytes != 0) || (!u.InputKnown && u.InputTokens != 0) || (!u.OutputKnown && u.OutputTokens != 0) {
		return false
	}
	if !u.CostKnown {
		return u.Currency == "" && u.CostMicros == 0
	}
	return len(u.Currency) == 3 && strings.IndexFunc(u.Currency, func(c rune) bool { return c < 'A' || c > 'Z' }) < 0
}

// Tokens is the sum of the known components of a validated value.
func (u Usage) Tokens() int64 { return u.InputTokens + u.OutputTokens }

func (u Usage) ValidMaximum() bool {
	return u.Valid() && u.Bytes > 0 && u.InputTokens > 0 && u.OutputTokens > 0
}

func (u Usage) Fits(max Usage) bool {
	return max.ValidMaximum() && u.Valid() && u.Bytes <= max.Bytes && u.InputTokens <= max.InputTokens && u.OutputTokens <= max.OutputTokens &&
		(!max.CostKnown || !u.CostKnown || u.Currency == max.Currency && u.CostMicros <= max.CostMicros)
}

// Budget describes one fixed accounting window. Empty selectors match
// everyone. A nil cost cap still enforces calls, bytes and tokens.
type Budget struct {
	ID, ActorID, BindingID, RouteID, AgentID, Model string
	StartsAt, EndsAt                                time.Time
	Calls, Bytes, Tokens                            int64
	CostMicros                                      *int64
	Currency                                        string
}

// ValidBudgetScope checks the identity needed for accounting. Consent,
// RBAC and evidence authorization are independent dispatch preconditions.
func ValidBudgetScope(s Scope, now time.Time) bool {
	for _, id := range []string{s.ActorID, s.SessionID, s.ClusterID, s.BindingID, s.Generation, s.AgentID, s.RouteID, s.Model} {
		if id == "" || len(id) > 1024 || strings.TrimSpace(id) != id {
			return false
		}
	}
	return s.AgentRev > 0 && s.RouteRev > 0 && s.PolicyRev > 0 && s.MaxBytes >= 0 && s.ExpiresAt.After(now)
}

// UsageCount uses decimal strings for exact sums across many budget
// windows. Individual measurements are int64, lifetime totals can exceed it.
type UsageCount struct {
	Known           string `json:"known"`
	Reserved        string `json:"reserved"`
	UnknownAttempts int64  `json:"unknownAttempts"`
}
type CurrencyUsage struct {
	Currency string     `json:"currency"`
	Micros   UsageCount `json:"micros"`
}
type UsageSummary struct {
	Attempts            int64           `json:"attempts"`
	Pending             int64           `json:"pending"`
	Uncertain           int64           `json:"uncertain"`
	Settled             int64           `json:"settled"`
	Bytes               UsageCount      `json:"bytes"`
	InputTokens         UsageCount      `json:"inputTokens"`
	OutputTokens        UsageCount      `json:"outputTokens"`
	Costs               []CurrencyUsage `json:"costs"`
	UnknownCostAttempts int64           `json:"unknownCostAttempts"`
}

type Scope struct {
	AgentPin        string    `json:"agentPin,omitempty"` // encrypted job only; changes on every handoff
	ActorID         string    `json:"actorId"`
	Groups          []string  `json:"-"`
	SessionID       string    `json:"sessionId"`
	InvestigationID string    `json:"investigationId"`
	Intent          string    `json:"intent,omitempty"`
	ContextTarget   string    `json:"contextTarget,omitempty"` // related graph pins cannot become roots
	LogUntil        time.Time `json:"logUntil,omitzero"`       // selected logs end before the live output deadline
	ClusterID       string    `json:"clusterId"`
	Generation      string    `json:"generation"`
	BindingID       string    `json:"bindingId"`
	AccessID        string    `json:"accessId,omitempty"`
	AccessRev       int64     `json:"accessRev,omitempty"`
	ReadPrincipal   string    `json:"readPrincipal,omitempty"` // Impersonated Kubernetes username for model reads.
	AssignmentID    string    `json:"assignmentId,omitempty"`
	AgentID         string    `json:"agentId"`
	AgentRev        int64     `json:"agentRev"`
	RouteID         string    `json:"routeId"`
	RouteRev        int64     `json:"routeRev"`
	Model           string    `json:"model"`
	PolicyRev       int64     `json:"policyRev"`
	Profile         string    `json:"profile"`
	Namespaces      []string  `json:"namespaces"`
	Targets         []string  `json:"targets"`
	Tools           []string  `json:"tools"`
	Fields          []string  `json:"fields"`
	Since           time.Time `json:"since"`
	Until           time.Time `json:"until"`
	ExpiresAt       time.Time `json:"expiresAt"`
	MaxBytes        int64     `json:"maxBytes"`
}

// ReadPin records an additional object used in a summary. Keep these in
// the server-side evidence only, never in the model or browser projection.
type ReadPin struct {
	Target string `json:"target"`
	Verb   string `json:"verb"`
}

// Evidence is the server-side record. Its scope is for reauthorization and
// must never be forwarded wholesale to a model or client.
type Evidence struct {
	Tool        string    `json:"tool,omitempty"`
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Scope       Scope     `json:"scope"`
	Target      string    `json:"target,omitempty"`
	Verb        string    `json:"verb"`
	Subresource string    `json:"subresource,omitempty"`
	ObservedAt  time.Time `json:"observedAt"`
	Sanitized   []byte    `json:"sanitized"`
	Available   bool      `json:"available"`
	Incomplete  bool      `json:"incomplete"`
	Truncated   bool      `json:"truncated"`
	EvidenceIDs []string  `json:"evidenceIds,omitempty"`
	ReadPins    []ReadPin `json:"readPins,omitempty"`
}

// Every allow rule is mandatory. Denies apply only to matching subjects
// and scope until ExpiresAt (zero means permanent for denies). A deny
// with no selectors blocks everyone. Supplying both
// actor IDs and groups requires membership in both sets.
type Policy struct {
	Effect     string    `json:"effect"`
	ActorIDs   []string  `json:"actorIds,omitempty"`
	Groups     []string  `json:"groups,omitempty"`
	Profile    string    `json:"profile"`
	Namespaces []string  `json:"namespaces"`
	Targets    []string  `json:"targets"`
	Tools      []string  `json:"tools"`
	Fields     []string  `json:"fields"`
	MaxLevel   *int      `json:"maxLevel,omitempty"` // absent defaults to 1, zero is an explicit ceiling
	Strict     bool      `json:"strict"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// MarshalJSON gives policy responses, encrypted grants and retry fingerprints
// the same UTC timestamp without mutating the caller's rules.
func (p Policy) MarshalJSON() ([]byte, error) {
	type wirePolicy Policy
	p.ExpiresAt = p.ExpiresAt.UTC()
	return json.Marshal(wirePolicy(p))
}

type Decision struct {
	AutoReadWorkload bool `json:"-"`
	// Local picker metadata, resolved only from the selected assignment.
	DefaultFor []string `json:"-"`
	AgentName  string   `json:"-"`
	Allowed    bool     `json:"allowed"`
	Reason     string   `json:"reason"`
	Scope      Scope    `json:"scope"`
	Strict     bool     `json:"strict"`
	Level      int      `json:"level"`
}

// ExportGrant holds the mandatory rules for one route revision. A legacy
// grant pins one model and agent directly. Shared routes use Assignments.
type ExportGrant struct {
	ID          string               `json:"id"`
	RouteID     string               `json:"routeId"`
	RouteRev    int64                `json:"routeRev"`
	Model       string               `json:"model,omitempty"`
	AgentID     string               `json:"agentId,omitempty"`
	AgentRev    int64                `json:"agentRev,omitempty"`
	Rules       []Policy             `json:"rules"`
	Assignments []Assignment         `json:"assignments,omitempty"`
	Workload    *WorkloadConstraints `json:"workload,omitempty"`
}

// Assignment pins a selectable model and agent revision on a shared route.
// Optional rules may only narrow the destination's permissions.
type Assignment struct {
	AutoReadWorkload bool     `json:"autoReadWorkload,omitempty"`
	DefaultFor       []string `json:"defaultFor,omitempty"`
	ID               string   `json:"id"`
	Model            string   `json:"model"`
	AgentID          string   `json:"agentId"`
	AgentRev         int64    `json:"agentRev"`
	Rules            []Policy `json:"rules,omitempty"`
}

// PolicyOperationID is optional on PUT. Reject explicit null, empty or
// noncanonical values so malformed requests cannot silently lose deduplication.
type PolicyOperationID string

func (id *PolicyOperationID) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	v, err := uuid.Parse(raw)
	if err != nil || v == uuid.Nil || v.String() != raw {
		return errors.New("invalid policy operation ID")
	}
	*id = PolicyOperationID(raw)
	return nil
}

// PolicySet is replaced atomically. The binding is unique even when a cluster
// name, creation timestamp or the local generation is reused.
type PolicySet struct {
	OperationID PolicyOperationID `json:"operationId,omitempty"`
	ClusterID   string            `json:"clusterId"`
	Generation  string            `json:"generation"`
	BindingID   string            `json:"bindingId"`
	Revision    int64             `json:"revision"`
	Grants      []ExportGrant     `json:"grants"`
}
