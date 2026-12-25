// Package schema defines the shared MCP registry contract without depending on the client.
package schema

import (
	"context"
	"encoding/json"
	"time"
)

const Protocol = "2026-07-28"

// Review binds independently attested server and capability permissions.
// Only the intersection of the two actor lists may invoke the tool.
type Review struct {
	Endpoint      string          `json:"endpoint"`
	ServerName    string          `json:"serverName"`
	ServerVersion string          `json:"serverVersion"`
	ServerActors  []string        `json:"serverActors"`
	ToolActors    []string        `json:"toolActors"`
	ServerReview  string          `json:"serverReview"`
	ToolReview    string          `json:"toolReview"`
	Definition    json.RawMessage `json:"definition"`
}

type Tool struct {
	Review
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	Protocol          string     `json:"protocol"`
	Digest            string     `json:"digest"`
	State             string     `json:"state"` // active, disabled, quarantined
	Reviewer          string     `json:"reviewer"`
	ReviewedAt        time.Time  `json:"reviewedAt"`
	ChangedBy         string     `json:"changedBy,omitempty"`
	ChangedAt         *time.Time `json:"changedAt,omitempty"`
	CredentialVersion int64      `json:"credentialVersion,omitempty"`
	// CredentialRevision fences edits even when no credential is usable.
	CredentialRevision int64 `json:"credentialRevision,omitempty"`
}

type Scope struct {
	// SessionValid checks the local sign-in family without DB or network I/O.
	SessionValid                                         func() bool
	ActorID, SessionID, ClusterID, Generation, BindingID string
	PolicyRev, CredentialVersion                         int64
	Authorize                                            func(context.Context) (string, error)
	Quarantine                                           func(context.Context) error
}

type Evidence struct {
	ToolID string          `json:"toolId"`
	Digest string          `json:"digest"`
	Result json.RawMessage `json:"result"`
}

type Store interface {
	ReviewMCP(context.Context, Scope, Tool) (Tool, error)
	ListMCP(ctx context.Context, scope Scope, admin bool, offset int) ([]Tool, error) // 25 records per page
	MCPTool(ctx context.Context, scope Scope, id string) (Tool, error)                // active + authorized, include credential version for scope actor, 0 if none
	DisableMCP(ctx context.Context, scope Scope, id string, quarantine bool) error
	SetMCPCredential(ctx context.Context, scope Scope, id, token string) error   // empty revokes
	MCPCredential(ctx context.Context, scope Scope, id string) (string, error)   // require exact positive version
	PreviewMCP(ctx context.Context, scope Scope, id, nonce, digest string) error // uuid, SHA256 hex of exact call, 2m
	ConsumeMCP(ctx context.Context, scope Scope, id, nonce, digest string) error // single-use
}
