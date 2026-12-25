package main

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/store"
)

// Reserve a bounded part of the existing connection budget. AI queries cannot
// occupy the last ordinary connection, even while a worker loses a lease.
func aiPoolSizes(c *config.Config) (int32, int32) {
	n := int32(c.Database.MaxConns)
	if !c.AI.Enabled {
		return n, 0
	}
	cfg, err := pgxpool.ParseConfig(c.Database.URL)
	if err != nil {
		return n, 0
	}
	if n <= 0 {
		n = max(10, cfg.MaxConns)
	}
	floor := int32(c.Database.MinConns)
	if floor <= 0 {
		floor = max(2, cfg.MinConns)
	}
	reserve := min(n/3, n-floor, 16)
	if reserve < 2 {
		return n, 0
	}
	return n - reserve, reserve
}

func aiContentLimit(c config.AIConfig) int64 {
	if c.ContentQuotaMiB < 0 || c.ContentQuotaMiB > 1048576 {
		return -1
	}
	switch c.Profile {
	case "", "homelab":
		if c.ContentQuotaMiB == 0 {
			return 256 << 20
		}
	case "standard", "enterprise":
	default:
		return -1
	}
	return int64(c.ContentQuotaMiB) << 20
}

func openAIStore(parent context.Context, db *store.DB, cfg *config.Config, capacity int32) (*store.AIStore, *pgxpool.Pool) {
	if !cfg.AI.Enabled || capacity < 2 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	pc := db.Pool.Config()
	pc.MaxConns, pc.MinConns, pc.MinIdleConns = capacity, 0, 0
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, nil
	}
	s := initAIStore(&store.DB{Pool: pool}, cfg)
	if s == nil || s.ConfigureAIContentQuota(ctx, aiContentLimit(cfg.AI)) != nil {
		pool.Close()
		return nil, nil
	}
	return s, pool
}

func aiOperations(s *store.AIStore, pool *pgxpool.Pool, scheduler *ai.Scheduler, workers bool) func(context.Context) (ai.Operations, error) {
	return func(ctx context.Context) (ai.Operations, error) {
		var out ai.Operations
		var err error
		out.RetainedBytes, out.LimitBytes, err = s.AIContentUsage(ctx)
		if err != nil {
			return out, err
		}
		out.Queued, out.Running, out.Waiting, out.ProviderFailures, err = s.AIActivity(ctx)
		if err != nil {
			return out, err
		}
		out.WorkerEnabled = workers
		out.Pressure = scheduler.Pressure()
		age := time.Since(out.Pressure.LastWorkerAt)
		out.WorkerRecent = workers && age >= 0 && age < time.Minute
		stats := pool.Stat()
		out.PoolInUse, out.PoolMax = stats.AcquiredConns(), stats.MaxConns()
		return out, nil
	}
}
