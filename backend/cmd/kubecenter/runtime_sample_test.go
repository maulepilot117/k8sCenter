package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"
)

func TestRuntimeSample(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	runtimeSnapshot(logger, "sample")
	var row map[string]any
	if err := json.Unmarshal(out.Bytes(), &row); err != nil {
		t.Fatal(err)
	}
	if len(row) != 9 || row["phase"] != "sample" || row["msg"] != "runtime sample" {
		t.Fatal("unexpected runtime fields")
	}
	for _, key := range []string{"heap_bytes", "last_live_bytes", "heap_objects", "gc_total"} {
		if v, ok := row[key].(float64); !ok || v < 0 {
			t.Fatal(key)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	go func() { observeRuntime(ctx, logger); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("sampler did not stop")
	}
}

func BenchmarkRuntimeSnapshot(b *testing.B) {
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	for b.Loop() {
		runtimeSnapshot(logger, "sample")
	}
}
