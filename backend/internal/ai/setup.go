package ai

import (
	"context"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// SetupBound checks only the caller's already-authorized scope and installed
// provider binding. It grants no access and never dials an external service.
func (i *Investigations) SetupBound(ctx context.Context, q contract.Scope) (Route, bool) {
	if i == nil || i.svc == nil || i.svc.Router == nil || i.Prepare == nil || i.CheckBinding == nil || ctx.Err() != nil {
		return Route{}, false
	}
	r, err := i.svc.Router.Resolve(ctx, q)
	if err != nil || !r.connection.Shared {
		return Route{}, false
	}
	key, err := i.svc.Router.Store.ConnectionCredential(ctx, q.ActorID, r.connection)
	defer clear(key)
	if err != nil || len(key) == 0 || ctx.Err() != nil || !i.CheckBinding(r, q, key) {
		return Route{}, false
	}
	return r, true
}

// MinimumRequestBytes encodes a one-character prompt using the installed
// provider without sending it. Actual evidence and tools can only add bytes.
// A zero result means even this minimal request could not be prepared.
func (i *Investigations) MinimumRequestBytes(r Route, d contract.Decision, m contract.ModelSnapshot, cfg contract.AgentConfig) int64 {
	d.Scope.MaxBytes = min(cfg.MaxBytes, 1<<20)
	model, maxUsage, req, err := investigationEnvelope(d.Scope, m, cfg.Instructions)
	if err != nil {
		return 0
	}
	req.Messages = append(req.Messages, contract.Message{Role: "user", Content: "?"})
	transfer, err := i.Prepare(r, d, req, maxUsage, model)
	if err != nil {
		return 0
	}
	sized, ok := transfer.(interface{ Size() int64 })
	if !ok {
		return 0
	}
	return sized.Size()
}
