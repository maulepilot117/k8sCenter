package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIConcurrentOwnerDelete(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	deleters, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer deleters.Close()
	users := NewUserStore(deleters)
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	parent, err := s.SaveConnection(t.Context(), "admin", contract.Connection{Shared: true, AllowPersonal: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("shared"))
	if err != nil {
		t.Fatal(err)
	}
	for name, remove := range map[string]func(context.Context, string) error{
		"direct": users.Delete, "admin-guarded": users.DeleteLeavingAnAdmin,
	} {
		t.Run(name, func(t *testing.T) {
			owner := newTestLocalUser(t, users)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			// Hold the insert after SaveConnection has checked the local owner
			// and acquired the key lock. Deletion must wait behind this writer.
			block, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer block.Rollback(context.Background())
			if _, err := block.Exec(ctx, "LOCK ai_credentials IN SHARE MODE"); err != nil {
				t.Fatal(err)
			}
			waiter := func(pid int32) int32 {
				t.Helper()
				for {
					var waiting int32
					if err := block.QueryRow(ctx, `SELECT COALESCE((SELECT pid FROM pg_locks
						WHERE NOT granted AND $1=ANY(pg_blocking_pids(pid)) LIMIT 1),0)`, pid).Scan(&waiting); err != nil {
						t.Fatal(err)
					}
					if waiting != 0 {
						return waiting
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			saved, deleted := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := s.SaveConnection(ctx, owner, contract.Connection{LocalOwner: true, TemplateID: parent.ID, TemplateRev: 1}, []byte("personal"))
				saved <- err
			}()
			writer := waiter(int32(block.Conn().PgConn().PID()))
			go func() { deleted <- remove(ctx, owner) }()
			waiter(writer)
			if err := block.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(<-saved, <-deleted); err != nil {
				t.Fatal(err)
			}
			var orphan bool
			if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_connections c
				LEFT JOIN ai_credentials k ON c.id=k.connection_id WHERE c.owner_id=$1
				AND (NOT c.revoked OR k.connection_id IS NOT NULL))`, owner).Scan(&orphan); err != nil || orphan {
				t.Fatalf("credential survived concurrent account deletion: orphan=%v err=%v", orphan, err)
			}
		})
	}
}

func TestAIDeleteLocalOwner(t *testing.T) {
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(47); err != nil {
		t.Fatal(err)
	}
	users := NewUserStore(pool)
	owner := newTestLocalUser(t, users)
	ctx := t.Context()
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	parent, err := s.SaveConnection(ctx, owner, contract.Connection{Shared: true, AllowPersonal: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("shared"))
	if err != nil {
		t.Fatal(err)
	}
	req := contract.Connection{LocalOwner: true, TemplateID: parent.ID, TemplateRev: 1}
	c, err := s.SaveConnection(ctx, owner, req, []byte("personal"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ai_models(connection_id,connection_revision,model) VALUES ($1,1,'m')`, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := users.Delete(ctx, owner); err != nil {
		t.Fatal(err)
	}
	var cleaned bool
	if err := pool.QueryRow(ctx, `SELECT revoked AND NOT EXISTS(SELECT FROM ai_credentials WHERE connection_id=$1)
		AND NOT EXISTS(SELECT FROM ai_models WHERE connection_id=$1) FROM ai_connections WHERE id=$1`, c.ID).Scan(&cleaned); err != nil || !cleaned {
		t.Fatalf("orphaned credentials or models: %v", err)
	}
	if _, err := s.SaveConnection(ctx, owner, req, []byte("late")); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatalf("late write: %v", err)
	}
	if _, err := s.Connection(ctx, "other", parent.ID, 1); err != nil {
		t.Fatalf("shared route removed: %v", err)
	}
}
