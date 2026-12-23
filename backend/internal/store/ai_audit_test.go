package store_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/store"
)

func TestAIAuditBoundary(t *testing.T) {
	url := os.Getenv("KUBECENTER_TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("KUBECENTER_TEST_REQUIRE_DATABASE") == "true" {
			t.Fatal("KUBECENTER_TEST_DATABASE_URL required")
		}
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	db, err := store.New(ctx, url, 4, 1, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	path := filepath.Join(t.TempDir(), "keys.json")
	keys := map[int]string{1: uuid.NewString()}
	mount := func(active int) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"active": active, "keys": keys})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".next", raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".next", path); err != nil {
			t.Fatal(err)
		}
	}
	mount(1)
	s, err := store.NewAIStoreWithKeyFile(db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	b := store.RecordBinding{OwnerID: uuid.NewString(), RowID: uuid.NewString(), Purpose: "connection", Revision: 1}
	canary := "private-" + uuid.NewString()
	data, version, err := s.Seal(b, []byte(canary))
	if err != nil || version != 1 || bytes.Contains(data, []byte(canary)) {
		t.Fatalf("seal v1: %v", err)
	}
	// Simulate a mounted-secret swap after reading a row but before opening it.
	keys[2] = uuid.NewString()
	mount(2)
	if got, err := s.Open(b, data, version); err != nil || string(got) != canary {
		t.Fatal("old record unreadable during rotation")
	}
	if _, v, err := s.Seal(b, []byte(canary)); err != nil || v != 2 {
		t.Fatalf("new writes did not rotate: version %d, %v", v, err)
	}
	other := b
	other.OwnerID = uuid.NewString()
	if _, err := s.Open(other, data, version); err == nil {
		t.Fatal("cross-owner read")
	}

	entry := contract.AuditEntry{ActorID: b.OwnerID, OperationID: uuid.NewString(), ClusterID: "local", Action: "dispatch", Verdict: "allow", AgentID: "triage", AgentRev: 1, RouteID: "gateway", RouteRev: 1, Model: "small", PolicyRev: 1}
	// Force an actual INSERT failure without altering the tables used by other tests.
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ro, err := store.NewAIStoreWithKeyFile(&store.DB{Pool: pool}, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	upstream := errors.New(canary)
	run := func(*contract.AuditEntry) error { calls++; return upstream }
	if err := ai.RunAudited(ctx, ro, entry, run); !errors.Is(err, ai.ErrAuditUnavailable) || calls != 0 {
		t.Fatalf("dispatch after failed audit: calls=%d err=%v", calls, err)
	}
	if err := ai.RunAudited(ctx, s, entry, run); !errors.Is(err, upstream) || calls != 1 {
		t.Fatal("expected one attempted dispatch")
	}
	rows, err := s.ListAudit(ctx, contract.AuditFilter{OperationID: entry.OperationID})
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected separate attempt and outcome, n=%d err=%v", len(rows), err)
	}
	if rows[0].AttemptID != rows[1].AttemptID || rows[0].Phase == rows[1].Phase {
		t.Fatal("events do not form one pair")
	}
	var leaked bool
	if err := db.Pool.QueryRow(ctx, "SELECT EXISTS (SELECT FROM ai_audit_events e WHERE strpos(to_jsonb(e)::text, $1)>0)", canary).Scan(&leaked); err != nil || leaked {
		t.Fatalf("audit canary check failed: leaked=%v err=%v", leaked, err)
	}
}
