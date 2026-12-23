// Package contract contains the wire records shared by AI services and storage.
package contract

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

var ErrConflict = errors.New("AI policy revision or registration changed")

type Scope struct {
	ActorID         string    `json:"actorId"`
	Groups          []string  `json:"-"`
	SessionID       string    `json:"sessionId"`
	InvestigationID string    `json:"investigationId"`
	ClusterID       string    `json:"clusterId"`
	Generation      string    `json:"generation"`
	BindingID       string    `json:"bindingId"`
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

// Every allow rule is mandatory. Denies apply only to matching subjects
// and scope. A deny with no selectors blocks everyone. Supplying both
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
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`
	Scope   Scope  `json:"scope"`
	Strict  bool   `json:"strict"`
	Level   int    `json:"level"`
}

// ExportGrant identifies a single approved route revision. It contains no credential.
type ExportGrant struct {
	ID       string   `json:"id"`
	RouteID  string   `json:"routeId"`
	RouteRev int64    `json:"routeRev"`
	Model    string   `json:"model"`
	AgentID  string   `json:"agentId"`
	AgentRev int64    `json:"agentRev"`
	Rules    []Policy `json:"rules"`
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
