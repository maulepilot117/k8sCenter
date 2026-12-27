package ai

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
		{"rollout", "check", "check"},
		{"connectivity", "check", "check"},
		{"network-policy", "check", "check"},
		{"volume", "check", "check"},
		{"findings", "check", "check"},
		{"helm-summary", "check", "check"},
		{"backup", "check", "check"},
		{"change-history", "check", "check"},
		{"resource-requests", "check", "check"},
	} {
		tools = append(tools, Tool{
			ID: spec.id, Version: 1, Field: spec.field, Kind: spec.kind,
			InputSchema:  json.RawMessage(`{"type":"object","properties":{"target":{"type":"string","minLength":1,"maxLength":1024}},"required":["target"],"additionalProperties":false}`),
			OutputSchema: json.RawMessage(`{"type":"object","properties":{"evidenceId":{"type":"string","format":"uuid"}},"required":["evidenceId"],"additionalProperties":false}`),
			Effect:       "read", Verbs: []string{"get"}, Destinations: []string{"registered-cluster"}, MaxSeconds: 10, MaxBytes: 64 << 10,
		})
		if spec.id == "events" || spec.id == "dependency-graph" {
			// A filtered list still requires namespace list permission.
			// Do not expand the verbs of previously published v1 references.
			v2 := tools[len(tools)-1]
			v2.Version = 2
			v2.Verbs = []string{"get", "list"}
			v2.InputSchema = slices.Clone(v2.InputSchema)
			v2.OutputSchema = slices.Clone(v2.OutputSchema)
			v2.Destinations = slices.Clone(v2.Destinations)
			tools = append(tools, v2)
		}
	}
	return tools
}

// InfrastructureTool maps an already validated Kubernetes kind to its
// single-object check. It does not imply permission to run the tool.
func InfrastructureTool(kind string) string {
	switch kind {
	case "Service", "EndpointSlice":
		return "connectivity"
	case "NetworkPolicy":
		return "network-policy"
	case "PersistentVolumeClaim":
		return "volume"
	}
	return ""
}

// NativeTarget uses the policy parser and the projection allowlist. A pin
// never grants access to an arbitrary dynamic API resource.
func NativeTarget(raw string) (schema.GroupVersionResource, string, string, string, string) {
	t, ok := parseTarget(raw)
	if !ok {
		return schema.GroupVersionResource{}, "", "", "", ""
	}
	key := t.gvr.GroupVersion().String() + "/" + t.gvr.Resource
	kind := projectedKinds[key]
	if kind == "" {
		kind = analysisKinds[key]
	}
	return t.gvr, t.namespace, t.name, t.uid, kind
}

// NativeToolTarget checks static eligibility both when offering a schema
// and before collection. Live authorization and UID checks still apply.
func NativeToolTarget(s contract.Scope, t Tool, raw string) bool {
	if s.ContextTarget != "" && raw != s.ContextTarget || !slices.Contains(s.Targets, raw) ||
		!slices.Contains(s.Tools, t.ID) || !slices.Contains(s.Fields, t.Field) || !AnalysisTarget(t.ID, raw) {
		return false
	}
	_, namespace, _, _, kind := NativeTarget(raw)
	if !slices.Contains(s.Namespaces, namespace) {
		return false
	}
	switch t.ID {
	case "deployment-status", "rollout":
		return kind == "Deployment"
	case "checks", "dependency-graph":
		return kind == "Deployment" || kind == "Pod"
	case "logs":
		return kind == "Pod" && (s.Profile == "extended" || s.Profile == "balanced")
	case "metrics":
		return kind == "Pod"
	case "connectivity", "network-policy", "volume":
		return InfrastructureTool(kind) == t.ID
	case "metadata", "events":
		return true
	default:
		return IsAnalysisTool(t.ID)
	}
}

// NativeArgs accepts exactly the reviewed input schema, including rejecting
// duplicate keys and alternate spellings before any cluster access.
func NativeArgs(args json.RawMessage) (string, error) {
	if len(args) <= 4096 {
		obj := decodeStructured(args)
		if target, ok := obj["target"].(string); ok && len(obj) == 1 && len(target) > 0 && len(target) <= 1024 {
			return target, nil
		}
	}
	return "", contract.ErrDispatchDenied
}

// AuthorizeCollection runs inside an authenticated backend call. The user is
// never reconstructed from worker-supplied IDs or serialized group claims.
func (a *Service) AuthorizeCollection(ctx context.Context, s contract.Scope, ref ToolRef) (*auth.User, contract.Decision, error) {
	u, ok := auth.UserFromContext(ctx)
	if !ok || u == nil || u.Scope != "" || u.ID != s.ActorID || u.SessionID != s.SessionID || u.KubernetesUsername == "" || a == nil || a.Agents == nil || !validScope(s, time.Now()) {
		return nil, denied(), contract.ErrDispatchDenied
	}
	s.Groups = slices.Clone(u.KubernetesGroups)
	_, level, err := a.Agents.checkRunFence(ctx, s)
	if err != nil {
		return nil, denied(), err
	}
	if s.AccessID != "" {
		if level != 1 || a.RecheckRead(ctx, u, s) != nil {
			return nil, denied(), contract.ErrDispatchDenied
		}
	} else if _, err := a.Router.Resolve(ctx, s); err != nil {
		return nil, denied(), contract.ErrDispatchDenied
	}
	d, cfg, err := a.Agents.constrainAgent(ctx, contract.Decision{Allowed: true, Scope: s, Level: level}, nil)
	if err == nil && (!slices.Contains(cfg.Tools, ref) || !slices.Contains(s.Tools, ref.ID)) {
		return nil, denied(), contract.ErrDispatchDenied
	}
	return u, d, err
}

// ProjectTool narrows only after the collector has verified the original
// scope against its durable run pin. Never overwrite a mismatched source.
func ProjectTool(d contract.Decision, t Tool, src Source, remaining int64) (Evidence, error) {
	if !d.Allowed || !reflect.DeepEqual(src.Scope, d.Scope) || src.Kind != t.Kind || !slices.Contains(d.Scope.Tools, t.ID) || !slices.Contains(d.Scope.Fields, t.Field) || remaining <= 0 || int64(len(src.Raw)) > t.MaxBytes {
		return Evidence{}, contract.ErrDispatchDenied
	}
	original := d.Scope
	if t.Kind == "check" {
		// A multi-tool grant cannot substitute another summary for this call.
		if name, _ := decodeStructured(src.Raw)["name"].(string); IsAnalysisTool(name) || IsAnalysisTool(t.ID) {
			if name != t.ID || !src.Complete || src.Truncated {
				return Evidence{}, contract.ErrDispatchDenied
			}
		}
	}
	cap := min(remaining, t.MaxBytes)
	if d.Scope.MaxBytes > 0 {
		cap = min(cap, d.Scope.MaxBytes)
	}
	d.Scope.MaxBytes = cap
	src.Scope = d.Scope
	// Empty and forbidden lists are indistinguishable. Only the verified
	// root contributes to this marker. It cannot carry any event content.
	if t.ID == "events" && t.Version == 2 && src.Kind == "event" && src.Scope.AccessID != "" && !src.Complete && !src.Truncated && len(src.Raw) == 0 {
		const unavailable = `{"status":"unavailable"}`
		now := time.Now()
		if d.Level != 1 || cap < int64(len(unavailable)) || !validScope(src.Scope, now) ||
			src.Verb != "get" || src.Subresource != "" || len(src.Contributors) != 0 ||
			src.ObservedAt.IsZero() || src.ObservedAt.Before(src.Scope.Since) || src.ObservedAt.After(now) || src.ObservedAt.After(src.Scope.Until) ||
			!validReadPins(src.Scope, "event-unavailable", src.Target, src.ReadPins) {
			return Evidence{}, contract.ErrDispatchDenied
		}
		return Evidence{ID: uuid.NewString(), Scope: cloneScope(original), Kind: "event-unavailable", Target: src.Target, Verb: "get",
			ReadPins: slices.Clone(src.ReadPins), ObservedAt: src.ObservedAt.UTC(), Available: true, Incomplete: true, Sanitized: []byte(unavailable)}, nil
	}
	// At either log ceiling no prefix is safe. Return an unavailable marker
	// without passing any bytes to a consumer or treating it as evidence.
	if t.ID == "logs" && src.Kind == "logs" && !src.Complete && src.Truncated && len(src.Raw) == 0 {
		p, ok := parseTarget(src.Target)
		now := time.Now()
		if !ok || p.gvr != (schema.GroupVersionResource{Version: "v1", Resource: "pods"}) || !validScope(d.Scope, now) ||
			src.ObservedAt.IsZero() || src.ObservedAt.After(now) || src.ObservedAt.Before(d.Scope.Since) ||
			(!d.Scope.Until.IsZero() && src.ObservedAt.After(d.Scope.Until)) ||
			d.Scope.Profile == "restricted" || !slices.Contains(d.Scope.Targets, src.Target) || src.Verb != "get" || src.Subresource != "log" || d.Level < 1 || d.Level > 3 {
			return Evidence{}, contract.ErrDispatchDenied
		}
		return Evidence{ID: uuid.NewString(), Scope: cloneScope(original), Target: src.Target, Kind: "logs", Verb: "get", Subresource: "log", ObservedAt: src.ObservedAt, Incomplete: true, Truncated: true}, nil
	}
	// Only complete structured summaries can describe partial discovery.
	partial, truncated := !src.Complete || src.Truncated, src.Truncated
	if t.Kind == "check" || t.Kind == "event" {
		src.Complete, src.Truncated = true, false
	}
	e, err := project(d, src, t.Field)
	if err != nil {
		return Evidence{}, err
	}
	// The next authorization must see the pinned scope, not the temporary
	// projection limits used to generate this observation.
	e.Scope = cloneScope(original)
	e.Incomplete = e.Incomplete || partial || t.ID == "deployment-status" && string(e.Sanitized) == unavailableDeploymentStatus
	e.Truncated = e.Truncated || truncated
	return e, nil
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
