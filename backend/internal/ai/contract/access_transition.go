package contract

import (
	"slices"
	"time"
)

// TransitionChecks use the same policy validation and registered tool
// versions as eligibility, without importing the service from the store.
type TransitionChecks struct {
	ValidPolicies func(PolicySet) bool
	Tools         func(AgentConfig, []string, []string) []string
}

// DenyMatchesData checks the non-subject selectors. Omitted selectors are
// wildcards, and overlap in each specified dimension denies the whole request.
func (r Policy) DenyMatchesData(s Scope) bool {
	overlaps := func(selector, requested []string) bool {
		return len(selector) == 0 || slices.ContainsFunc(selector, func(v string) bool { return slices.Contains(requested, v) })
	}
	return (r.Profile == "" || r.Profile == s.Profile) &&
		overlaps(r.Namespaces, s.Namespaces) && overlaps(r.Targets, s.Targets) &&
		overlaps(r.Tools, s.Tools) && overlaps(r.Fields, s.Fields)
}

// AccessTransitionRequest never supplies a policy, connection or principal.
// All authority is derived from the current registered grant.
type AccessTransitionRequest struct {
	GrantID      string   `json:"grantId"`
	AssignmentID string   `json:"assignmentId,omitempty"`
	Reverse      bool     `json:"reverse"`
	Changes      []string `json:"changes"`
}

type AccessTransitionApply struct {
	AccessTransitionRequest
	OperationID PolicyOperationID `json:"operationId"`
	PolicyRev   int64             `json:"policyRev"`
	RouteRev    int64             `json:"routeRev"`
	Digest      string            `json:"digest"`
	ExpiresAt   time.Time         `json:"expiresAt"`
	Confirmed   []string          `json:"confirmed"`
}

type AccessTransitionPreview struct {
	AccessTransitionRequest
	Available  []string              `json:"available"`
	BindingID  string                `json:"bindingId"`
	Generation string                `json:"generation"`
	PolicyRev  int64                 `json:"policyRev"`
	RouteRev   int64                 `json:"routeRev"`
	Digest     string                `json:"digest"`
	ExpiresAt  time.Time             `json:"expiresAt"`
	Before     AccessTransitionScope `json:"before"`
	After      AccessTransitionScope `json:"after"`
}

type AccessTransitionScope struct {
	RouteID           string             `json:"routeId"`
	RouteRev          int64              `json:"routeRev"`
	Endpoint          string             `json:"endpoint"`
	Provider          string             `json:"provider"`
	Model             string             `json:"model"`
	AgentID           string             `json:"agentId"`
	AgentRev          int64              `json:"agentRev"`
	ActorIDs          []string           `json:"actorIds"`
	Groups            [][]string         `json:"groups"`
	Namespaces        []string           `json:"namespaces"`
	Targets           []string           `json:"targets"`
	Fields            []string           `json:"fields"`
	Tools             []string           `json:"tools"`
	Profile           string             `json:"profile"`
	Level             int                `json:"level"`
	ExpiresAt         time.Time          `json:"expiresAt"`
	Strict            bool               `json:"strict"`
	AutomaticWorkload bool               `json:"automaticWorkload"`
	BudgetRequired    bool               `json:"budgetRequired"`
	Budgets           []TransitionBudget `json:"budgets"`
	Denies            int                `json:"denies"`
	Blocked           bool               `json:"blocked"`
}

type TransitionBudget struct {
	ID         string    `json:"id"`
	ActorID    string    `json:"actorId,omitempty"`
	BindingID  string    `json:"bindingId,omitempty"`
	RouteID    string    `json:"routeId,omitempty"`
	AgentID    string    `json:"agentId,omitempty"`
	Model      string    `json:"model,omitempty"`
	StartsAt   time.Time `json:"startsAt"`
	EndsAt     time.Time `json:"endsAt"`
	Calls      int64     `json:"calls,string"`
	Bytes      int64     `json:"bytes,string"`
	Tokens     int64     `json:"tokens,string"`
	CostMicros *int64    `json:"costMicros,string,omitempty"`
	Currency   string    `json:"currency,omitempty"`
}

type AccessTransitionResult struct {
	PolicyRev int64 `json:"policyRev"`
	Reverse   bool  `json:"reverse"`
}

type AccessTransitionMarker struct {
	GrantID      string `json:"grantId"`
	AssignmentID string `json:"assignmentId,omitempty"`
	PolicyRev    int64  `json:"policyRev"`
	Endpoint     string `json:"endpoint"`
}
