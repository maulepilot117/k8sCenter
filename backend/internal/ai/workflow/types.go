// Package workflow defines bounded adapters over reviewed read-only tools.
package workflow

import (
	"context"
	"encoding/json"
	"time"

	mcp "github.com/kubecenter/kubecenter/internal/ai/mcp/schema"
)

type Definition struct {
	ID      string   `json:"id"`
	Version int64    `json:"version"`
	Actors  []string `json:"actors"`
	Budget  int      `json:"budget"` // maximum cumulative remote seconds reserved
	Steps   []Step   `json:"steps"`
}
type Step struct {
	ID      string           `json:"id"`
	ToolID  string           `json:"toolId"`
	Digest  string           `json:"digest"`
	Timeout int              `json:"timeout"`
	Inputs  map[string]Input `json:"inputs"`
}
type Input struct {
	Value json.RawMessage `json:"value,omitempty"`
	From  string          `json:"from,omitempty"`
	Field string          `json:"field,omitempty"`
}
type Tool = mcp.Tool
type Workflow struct {
	Definition
	Required []string `json:"required"` // ordered unique tool IDs
	Cost     int      `json:"cost"`     // sum of step timeouts
}
type Revision struct {
	Definition
	NextVersion int64     `json:"nextVersion,omitempty"` // admin history only, across all pages
	State       string    `json:"state"`                 // active, disabled, superseded
	Reviewer    string    `json:"reviewer"`
	CreatedAt   time.Time `json:"createdAt"`
}
type Result struct {
	Step   string          `json:"step"`
	ToolID string          `json:"toolId"`
	Digest string          `json:"digest"`
	Output json.RawMessage `json:"output,omitempty"`
}
type Run struct {
	ID          string           `json:"id"`
	WorkflowID  string           `json:"workflowId"`
	Version     int64            `json:"version"`
	State       string           `json:"state"` // ready, running, paused, completed, cancelled, failed, expired
	Next        int              `json:"next"`  // zero-based
	Spent       int              `json:"spent"`
	Budget      int              `json:"budget"`
	Results     []Result         `json:"results"`
	CreatedAt   time.Time        `json:"createdAt"`
	ExpiresAt   time.Time        `json:"expiresAt"`
	Epoch       int64            `json:"epoch"` // control and lease fence
	Credentials map[string]int64 `json:"-"`     // tool ID -> credential version at start
}

// Scope uses the same live sign-in and cluster registration as MCP.
type Scope = mcp.Scope
type Store interface {
	WorkflowTool(ctx context.Context, a Scope, id string) (Tool, error) // admin review only
	PublishWorkflow(context.Context, Scope, Definition) (Revision, error)
	ListWorkflows(ctx context.Context, a Scope, admin bool, offset int) ([]Revision, error)
	GetWorkflow(ctx context.Context, a Scope, id string, version int64) (Revision, error) // active, allowed
	DisableWorkflow(ctx context.Context, a Scope, id string, version int64) error
	StartWorkflow(ctx context.Context, a Scope, d Definition, credentials map[string]int64) (Run, error)
	WorkflowHistory(ctx context.Context, a Scope, offset int) ([]Run, error) // metadata only
	WorkflowRun(ctx context.Context, a Scope, id string) (Run, error)        // owner and session, includes results
	ControlWorkflow(ctx context.Context, a Scope, id, action string, epoch int64) (Run, error)
	ClaimWorkflow(ctx context.Context, a Scope, r Run) (Run, error) // after one-shot MCP consent, reserve step and return updated running lease
	CheckWorkflow(ctx context.Context, a Scope, r Run) error
	FinishWorkflow(ctx context.Context, a Scope, r Run, result *Result) (Run, error) // nil means failed
}
