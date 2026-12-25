package ai

import (
	"context"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// SetupBound checks only the caller's already-authorized scope and installed
// provider binding. It grants no access and never dials an external service.
func (i *Investigations) SetupBound(ctx context.Context, q contract.Scope) bool {
	if i == nil || i.svc == nil || i.svc.Router == nil || i.Prepare == nil || i.CheckBinding == nil || ctx.Err() != nil {
		return false
	}
	r, err := i.svc.Router.Resolve(ctx, q)
	if err != nil || !r.connection.Shared {
		return false
	}
	key, err := i.svc.Router.Store.ConnectionCredential(ctx, q.ActorID, r.connection)
	defer clear(key)
	return err == nil && len(key) > 0 && ctx.Err() == nil && i.CheckBinding(r, q, key)
}
