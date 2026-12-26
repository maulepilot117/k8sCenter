package contract

import (
	"errors"
	"time"
)

var (
	ErrInvalidAgent  = errors.New("invalid AI agent configuration")
	ErrAgentNotFound = errors.New("AI agent revision not found")
)

type ToolRef struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

type AgentConfig struct {
	Name            string    `json:"name"`
	Description     string    `json:"description"`
	Instructions    string    `json:"instructions"`
	ClusterID       string    `json:"clusterId"`
	BindingID       string    `json:"bindingId"`
	RouteID         string    `json:"routeId"`
	Model           string    `json:"model"`
	Profile         string    `json:"profile"`
	RouteRev        int64     `json:"routeRev"`
	MaxBytes        int64     `json:"maxBytes"`
	Groups          []string  `json:"groups"`
	ActorIDs        []string  `json:"actorIds"`
	Namespaces      []string  `json:"namespaces"`
	Fields          []string  `json:"fields"`
	MemorySources   []string  `json:"memorySources"`
	Tools           []ToolRef `json:"tools"`
	MaxLevel        int       `json:"maxLevel"`
	MaxCalls        int       `json:"maxCalls"`
	MaxSeconds      int       `json:"maxSeconds"`
	MaxOutputTokens int64     `json:"maxOutputTokens,omitempty"` // zero uses the provider default
}

type AgentRevision struct {
	Action       string      `json:"action"`
	SourceID     string      `json:"sourceId,omitempty"`
	SourceRev    int64       `json:"sourceRev,omitempty"`
	ActiveRev    int64       `json:"activeRev"`
	ID           string      `json:"id"`
	State        string      `json:"state"`
	OwnerID      string      `json:"ownerId"`
	PublisherID  string      `json:"publisherId"`
	OperationID  string      `json:"operationId"`
	Revision     int64       `json:"revision"`
	DisableEpoch int64       `json:"disableEpoch"`
	Changed      []string    `json:"changed"`
	CreatedAt    time.Time   `json:"createdAt"`
	Config       AgentConfig `json:"config"`
}
