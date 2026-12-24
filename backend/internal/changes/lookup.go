package changes

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/store"
)

// Get reads the persisted receipt for internal reconciliation. Callers must
// verify actor, cluster, generation and digest before using its observations.
func (s *Service) Get(ctx context.Context, id uuid.UUID) (*store.ChangeReceipt, error) {
	if !s.Available() {
		return nil, &StoreUnavailableError{Step: "read", Err: errors.New("no receipt store configured")}
	}
	return s.receipts.Get(ctx, id)
}
