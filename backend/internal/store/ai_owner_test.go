package store

import (
	"errors"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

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
