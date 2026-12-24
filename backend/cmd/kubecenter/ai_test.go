package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/store"
)

type aiMaintenanceProbe struct {
	prune, rotate, credentials, jobs, agents int
	backlog                                  bool
}

func (p *aiMaintenanceProbe) PruneAudit(_ context.Context, limit int) (int64, error) {
	p.prune++
	if p.backlog {
		return int64(limit), nil
	}
	return 0, nil
}
func (p *aiMaintenanceProbe) RewrapGrants(context.Context, int) (int, error) {
	p.rotate++
	return 0, nil
}

func (p *aiMaintenanceProbe) RewrapCredentials(_ context.Context, limit int) (int, error) {
	p.credentials += limit
	return 0, nil
}

func (p *aiMaintenanceProbe) RewrapJobs(ctx context.Context, limit int) (int, error) {
	if ctx.Err() == nil {
		p.jobs += limit
	}
	return 0, ctx.Err()
}

func (p *aiMaintenanceProbe) RewrapAgents(ctx context.Context, limit int) (int, error) {
	p.agents += limit
	return 0, ctx.Err()
}

func TestAIMaintenance(t *testing.T) {
	p := &aiMaintenanceProbe{backlog: true}
	if !maintainAI(t.Context(), slog.Default(), p, false) || p.prune != 8 || p.rotate != 0 || p.credentials != 0 || p.jobs != 0 || p.agents != 0 {
		t.Fatalf("expected bounded keyless catch-up, got %+v", p)
	}
	p.backlog = false
	if maintainAI(t.Context(), slog.Default(), p, true) || p.prune != 9 || p.rotate != 1 || p.credentials != 32 || p.jobs != 32 || p.agents != 32 {
		t.Fatalf("expected one empty sweep and rotation, got %+v", p)
	}
}

func TestAIKeyConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mounted.json")
	t.Setenv("KUBECENTER_AI_ENABLED", "true")
	t.Setenv("KUBECENTER_AI_KEYFILE", path)
	t.Setenv("KUBECENTER_AI_ENCRYPTIONKEY", "")
	cfg, err := config.Load("")
	if err != nil || cfg.AI.KeyFile != path || !cfg.AI.Enabled {
		t.Fatalf("AI key file config: %v", err)
	}
	db := &store.DB{}
	if initAIStore(db, cfg) != nil {
		t.Fatal("accepted absent key file")
	}
	if err := os.WriteFile(path, []byte(`{"active":1,"keys":{"1":"abcdefghijklmnopqrstuvwxyz0123456789"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if initAIStore(db, cfg) == nil {
		t.Fatal("valid key file disabled AI")
	}
	cfg.AI.EncryptionKey = strings.Repeat("x", 32)
	if initAIStore(db, cfg) != nil {
		t.Fatal("accepted competing key sources")
	}
	cfg.AI.KeyFile = ""
	if initAIStore(db, cfg) == nil {
		t.Fatal("version 1 env key no longer supported")
	}
	cfg.AI.Enabled = false
	if initAIStore(db, cfg) != nil {
		t.Fatal("created AI storage while disabled")
	}
}
