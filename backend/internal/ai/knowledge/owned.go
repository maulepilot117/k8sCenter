package knowledge

import (
	"context"
	"errors"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// OwnedItem provides just enough information for the owner to revoke an
// item after losing source access. It never authorizes or decrypts a body.
type OwnedItem struct {
	ID              string `json:"id"`
	Revision        int64  `json:"revision"`
	InvestigationID string `json:"investigationId,omitempty"`
}

func (k *Knowledge) Owned(ctx context.Context, actor *auth.User, after string) ([]OwnedItem, error) {
	if after != "" && !canonicalID(after) {
		return nil, contract.ErrInvalidJob
	}
	u, _, _, err := k.principal(ctx, actor)
	if err != nil {
		return nil, err
	}
	ids, err := k.Store.OwnedKnowledgeIDs(ctx, k.Cluster, u.ID, after)
	if err != nil {
		return nil, err
	}
	items := []OwnedItem{}
	for _, id := range ids[:min(len(ids), maxCandidates)] {
		m, err := k.Store.KnowledgeMeta(ctx, k.Cluster, id)
		if errors.Is(err, contract.ErrNoJob) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if m.ID != id || m.OwnerID != u.ID || m.ClusterID != k.Cluster || !m.ExpiresAt.After(time.Now()) {
			continue
		}
		item := OwnedItem{ID: id, Revision: m.Revision}
		if m.Kind == "share" && len(m.SourceIDs) == 1 {
			item.InvestigationID = m.SourceIDs[0]
		}
		items = append(items, item)
	}
	return items, nil
}
