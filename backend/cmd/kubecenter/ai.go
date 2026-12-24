package main

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/store"
)

// Fail closed on ambiguous configuration. Never fall back from a broken
// Secret mount to an environment key or the ordinary database key.
func initAIStore(db *store.DB, cfg *config.Config) *store.AIStore {
	if !cfg.AI.Enabled || db == nil {
		return nil
	}
	if cfg.AI.KeyFile != "" {
		if cfg.AI.EncryptionKey != "" {
			return nil
		}
		s, err := store.NewAIStoreWithKeyFile(db, cfg.ClusterID, cfg.AI.KeyFile)
		if err != nil {
			return nil
		}
		return s
	}
	if len(strings.TrimSpace(cfg.AI.EncryptionKey)) < 32 {
		return nil
	}
	return store.NewAIStore(db, cfg.ClusterID, cfg.AI.EncryptionKey)
}

type aiMaintenance interface {
	PruneAudit(context.Context, int) (int64, error)
	RewrapGrants(context.Context, int) (int, error)
	RewrapCredentials(context.Context, int) (int, error)
	RewrapJobs(context.Context, int) (int, error)
	RewrapAgents(context.Context, int) (int, error)
}

// Limit cleanup time and row locks even after a large retention reduction.
// Return true if there may be more work or a sweep needs a retry.
func maintainAI(ctx context.Context, logger *slog.Logger, s aiMaintenance, rotate bool) bool {
	if rotate {
		batch, cancel := context.WithTimeout(ctx, 10*time.Second)
		n, err := s.RewrapGrants(batch, 32)
		if err != nil {
			logger.Warn("AI grant rewrap failed, retain all key versions and verify the mounted key file")
		} else if n > 0 {
			logger.Info("AI grants rewrapped", "count", n)
		}
		n, err = s.RewrapCredentials(batch, 32)
		if err != nil {
			logger.Warn("AI credential rewrap failed, retain all key versions and verify the mounted key file")
		} else if n > 0 {
			logger.Info("AI credentials rewrapped", "count", n)
		}
		n, err = s.RewrapJobs(batch, 32)
		if err != nil {
			logger.Warn("AI job and event rewrap failed, retain all key versions and verify the mounted key file")
		} else if n > 0 {
			logger.Info("AI jobs and events rewrapped", "count", n)
		}
		n, err = s.RewrapAgents(batch, 32)
		cancel()
		if err != nil {
			logger.Warn("AI agent rewrap failed, retain all key versions and verify the mounted key file")
		} else if n > 0 {
			logger.Info("AI agent revisions rewrapped", "count", n)
		}
	}
	batch, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var removed int64
	for range 8 {
		n, err := s.PruneAudit(batch, 500)
		if err != nil {
			logger.Warn("AI audit retention sweep failed")
			return true
		}
		removed += n
		// Each attempt has one or two rows. Fewer than 500 rows
		// guarantees the attempt limit was not reached.
		if n < 500 {
			return false
		}
	}
	logger.Info("AI audit retention batch limit reached", "removed", removed)
	return true
}
