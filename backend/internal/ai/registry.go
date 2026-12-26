package ai

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"sort"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type AgentStore interface {
	Agent(context.Context, string, int64) (AgentRevision, error)
	SaveAgent(context.Context, AgentRevision, int64, contract.Scope) (AgentRevision, error)
	Agents(context.Context, string, int, int64) ([]AgentRevision, error)
}

// Copy the registry for a mutation. ActorID is the authenticated administrator,
// never a field on the submitted revision. Validate checks live configuration.
type Registry struct {
	Store    AgentStore
	Tools    []Tool
	ActorID  string
	Validate func(context.Context, AgentRevision) (contract.Scope, error)
}

// Pinned deliberately permits an older publication until disabled. A later
// rollback must not resurrect approvals for any previous disable epoch.
func (r *Registry) Pinned(ctx context.Context, id string, rev int64) (AgentRevision, error) {
	if r == nil || r.Store == nil || rev <= 0 {
		return AgentRevision{}, contract.ErrDispatchDenied
	}
	a, err := r.Store.Agent(ctx, id, rev)
	if err != nil {
		return AgentRevision{}, err
	}
	head, err := r.Store.Agent(ctx, id, 0)
	if err != nil {
		return AgentRevision{}, err
	}
	if a.ID != id || a.Revision != rev || a.State != "published" || head.ID != id || head.ActiveRev < rev || head.DisableEpoch != a.DisableEpoch {
		return AgentRevision{}, contract.ErrDispatchDenied
	}
	if seed, ok := contract.BuiltinAgent(id); ok && !reflect.DeepEqual(a.Config, seed.Config) {
		return AgentRevision{}, contract.ErrDispatchDenied
	}
	return a, nil
}

// Keep the diff useful without copying instructions, permissions or audience
// into plaintext audit metadata. The two full revisions remain encrypted.
func agentChanges(prev, next AgentRevision) []string {
	fields := func(c contract.AgentConfig) map[string]json.RawMessage {
		raw, _ := json.Marshal(c)
		var m map[string]json.RawMessage
		_ = json.Unmarshal(raw, &m)
		return m
	}
	old := fields(prev.Config)
	changed := []string{}
	for key, v := range fields(next.Config) {
		if !slices.Equal(old[key], v) {
			changed = append(changed, key)
		}
		delete(old, key)
	}
	// Optional fields disappear from JSON when reset to automatic.
	for key := range old {
		changed = append(changed, key)
	}
	if prev.State != next.State {
		changed = append(changed, "state")
	}
	sort.Strings(changed)
	return changed
}

func (r *Registry) Publish(ctx context.Context, draft AgentRevision, expectedRev int64) (AgentRevision, error) {
	return r.saveRevision(ctx, "publish", draft, expectedRev)
}

func (r *Registry) Draft(ctx context.Context, draft AgentRevision, expectedRev int64) (AgentRevision, error) {
	return r.saveRevision(ctx, "draft", draft, expectedRev)
}

func (r *Registry) Clone(ctx context.Context, draft AgentRevision) (AgentRevision, error) {
	return r.saveRevision(ctx, "clone", draft, 0)
}

func (r *Registry) Disable(ctx context.Context, draft AgentRevision, expectedRev int64) (AgentRevision, error) {
	return r.saveRevision(ctx, "disable", draft, expectedRev)
}

func (r *Registry) Rollback(ctx context.Context, draft AgentRevision, expectedRev int64) (AgentRevision, error) {
	return r.saveRevision(ctx, "rollback", draft, expectedRev)
}

func (r *Registry) saveRevision(ctx context.Context, action string, in AgentRevision, expected int64) (AgentRevision, error) {
	var prev, zero AgentRevision
	if r == nil || r.Store == nil || !validIdentity(r.ActorID) {
		return zero, contract.ErrDispatchDenied
	}
	_, builtin := contract.BuiltinAgent(in.ID)
	if expected < 0 || !validUUID(in.OperationID) || (!builtin && !validUUID(in.ID)) || builtin && (action != "disable" && action != "rollback") {
		return zero, contract.ErrInvalidAgent
	}
	a := AgentRevision{ID: in.ID, OperationID: in.OperationID, OwnerID: r.ActorID, PublisherID: r.ActorID, Action: action, Revision: expected + 1, Config: in.Config}
	if expected > 0 {
		var err error
		prev, err = r.Store.Agent(ctx, in.ID, expected)
		if err != nil {
			return zero, err
		}
		a.OwnerID, a.ActiveRev, a.DisableEpoch = prev.OwnerID, prev.ActiveRev, prev.DisableEpoch
	}
	switch action {
	case "disable":
		if expected == 0 {
			return zero, contract.ErrInvalidAgent
		}
		a.State = "disabled"
		a.Config = prev.Config
		a.DisableEpoch++
		a.ActiveRev = 0
	case "clone", "rollback":
		if in.SourceRev <= 0 || !validIdentity(in.SourceID) || action == "rollback" && (in.SourceID != in.ID || in.SourceRev > expected) || action == "clone" && in.SourceID == in.ID {
			return zero, contract.ErrInvalidAgent
		}
		src, err := r.Store.Agent(ctx, in.SourceID, in.SourceRev)
		if err != nil {
			return zero, err
		}
		if src.State != "published" {
			return zero, contract.ErrInvalidAgent
		}
		a.Config, a.SourceID, a.SourceRev = src.Config, src.ID, src.Revision
		if action == "clone" {
			a.State = "draft"
		} else {
			a.State = "published"
		}
	case "publish", "draft":
		if err := r.ValidateConfig(a.Config); err != nil {
			return zero, err
		}
		a.State = "draft"
		if action == "publish" {
			a.State = "published"
		}
	default:
		return zero, contract.ErrInvalidAgent
	}
	// The validated scope is a transient write precondition, never revision data.
	var validated contract.Scope
	if a.State == "published" {
		if seed, ok := contract.BuiltinAgent(a.ID); ok {
			if !reflect.DeepEqual(a.Config, seed.Config) {
				return zero, contract.ErrInvalidAgent
			}
		} else {
			if r.Validate == nil {
				return zero, contract.ErrDispatchDenied
			}
			if err := r.ValidateConfig(a.Config); err != nil {
				return zero, err
			}
			var err error
			validated, err = r.Validate(ctx, a)
			if err != nil {
				return zero, err
			}
		}
		a.ActiveRev = a.Revision
	}
	a.Changed = agentChanges(prev, a)
	return r.Store.SaveAgent(ctx, a, expected, validated)
}
