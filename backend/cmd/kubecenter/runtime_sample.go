package main

import (
	"context"
	"log/slog"
	"runtime/metrics"
	"time"

	"github.com/kubecenter/kubecenter/pkg/version"
)

// Read aggregate counters without forcing a GC or enumerating heap objects.
// The last completed GC's live heap is distinct from current allocation.
func runtimeSnapshot(logger *slog.Logger, phase string) {
	if !logger.Enabled(context.Background(), slog.LevelInfo) {
		return
	}
	samples := []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/gc/heap/live:bytes"},
		{Name: "/gc/heap/objects:objects"},
		{Name: "/gc/cycles/total:gc-cycles"},
	}
	metrics.Read(samples)
	for _, s := range samples {
		if s.Value.Kind() != metrics.KindUint64 {
			return
		}
	}
	logger.Info("runtime sample", "phase", phase, "revision", version.Commit,
		"heap_bytes", samples[0].Value.Uint64(), "last_live_bytes", samples[1].Value.Uint64(),
		"heap_objects", samples[2].Value.Uint64(), "gc_total", samples[3].Value.Uint64())
}

func observeRuntime(ctx context.Context, logger *slog.Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runtimeSnapshot(logger, "sample")
		}
	}
}
