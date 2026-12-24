package ai

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type ToolRef = contract.ToolRef

// A tool describes one reviewed version. Collect belongs to the backend only.
// Its argument is an exact, authorized target pin, never an arbitrary API path.
type Tool struct {
	ID           string                                                        `json:"id"`
	Version      int64                                                         `json:"version"`
	InputSchema  json.RawMessage                                               `json:"inputSchema"`
	OutputSchema json.RawMessage                                               `json:"outputSchema"`
	Effect       string                                                        `json:"effect"`
	Verbs        []string                                                      `json:"verbs"`
	Destinations []string                                                      `json:"destinations"`
	Field        string                                                        `json:"field"`
	Kind         string                                                        `json:"kind"`
	MaxBytes     int64                                                         `json:"maxBytes"`
	MaxSeconds   int                                                           `json:"maxSeconds"`
	Collect      func(context.Context, contract.Scope, string) (Source, error) `json:"-"`
}

// NativeTools returns independent catalog entries. The result of a model tool
// call is a reference. Its projected evidence goes through separate consent
// and export checks. No collector is registered merely by listing a tool.
func NativeTools() []Tool {
	var tools []Tool
	for _, spec := range []struct{ id, field, kind string }{
		{"deployment-status", "status", "object"},
		{"events", "event", "event"},
		{"dependency-graph", "graph", "graph"},
		{"sanitized-diff", "diff", "diff"},
		{"checks", "check", "check"},
		{"metadata", "metadata", "object"},
		{"metrics", "metrics", "metrics"},
		{"logs", "logs", "logs"},
	} {
		tools = append(tools, Tool{
			ID: spec.id, Version: 1, Field: spec.field, Kind: spec.kind,
			InputSchema:  json.RawMessage(`{"type":"object","properties":{"target":{"type":"string","minLength":1,"maxLength":1024}},"required":["target"],"additionalProperties":false}`),
			OutputSchema: json.RawMessage(`{"type":"object","properties":{"evidenceId":{"type":"string","format":"uuid"}},"required":["evidenceId"],"additionalProperties":false}`),
			Effect:       "read", Verbs: []string{"get"}, Destinations: []string{"registered-cluster"}, MaxSeconds: 10, MaxBytes: 64 << 10,
		})
	}
	return tools
}

// Fail closed on duplicate registrations or schema/effect drift under an
// existing version. Only the implementation can be attached at startup.
func (r *Registry) catalogTool(ref ToolRef) (Tool, bool) {
	var found Tool
	for _, t := range r.Tools {
		if t.ID != ref.ID || t.Version != ref.Version {
			continue
		}
		if found.ID != "" {
			return Tool{}, false
		}
		found = t
	}
	collect := found.Collect
	found.Collect = nil
	for _, approved := range NativeTools() {
		if approved.ID == ref.ID && approved.Version == ref.Version && reflect.DeepEqual(found, approved) {
			approved.Collect = collect
			return approved, true
		}
	}
	return Tool{}, false
}
