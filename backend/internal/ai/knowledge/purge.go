package knowledge

import (
	"context"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func (k *Knowledge) Forget(ctx context.Context, u *auth.User, id string, revision int64) error {
	return k.forget(ctx, u, id, revision, nil)
}

// ForgetBound also verifies the HTTP parent without requiring plaintext or
// continued access to the underlying evidence. Empty parent means /memory.
func (k *Knowledge) ForgetBound(ctx context.Context, u *auth.User, id string, revision int64, parent string) error {
	return k.forget(ctx, u, id, revision, &parent)
}

func (k *Knowledge) forget(ctx context.Context, u *auth.User, id string, revision int64, parent *string) error {
	if !canonicalID(id) || revision <= 0 {
		return contract.ErrInvalidJob
	}
	live, _, _, err := k.principal(ctx, u)
	if err != nil {
		return err
	}
	m, err := k.Store.KnowledgeMeta(ctx, k.Cluster, id)
	if err != nil {
		return err
	}
	if m.ID != id || m.ClusterID != k.Cluster || m.OwnerID != live.ID {
		return contract.ErrNoJob
	}
	if parent != nil {
		if *parent == "" && m.Kind == "share" || *parent != "" && (m.Kind != "share" || len(m.SourceIDs) != 1 || m.SourceIDs[0] != *parent) {
			return contract.ErrNoJob
		}
	}
	if m.Revision != revision {
		return contract.ErrConflict
	}
	if err := k.Store.DeleteKnowledge(ctx, k.Cluster, live.ID, id, revision); err != nil {
		return err
	}
	if k.Invalidate != nil {
		k.Invalidate(ctx, id)
	}
	return nil
}

func (k *Knowledge) Purge(ctx context.Context) error {
	if k == nil || k.Store == nil {
		return contract.ErrNoJob
	}
	return k.Store.PurgeKnowledge(ctx)
}
