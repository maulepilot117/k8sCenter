package store

import (
	"context"
	"errors"
	"testing"
)

// A duplicate name and a missing id are caller mistakes, reported as named
// errors so the handlers answer 409 and 404 rather than 500 or a vague 400.
func TestClusterStore_NamedErrors(t *testing.T) {
	pool := testDB(t)
	ctx := t.Context()
	s := NewClusterStore(pool, "clusters-test-encryption-key-0123456789")

	name := testOwnerID(t)
	ids := []string{name + "-a", name + "-b"}
	t.Cleanup(func() {
		for _, id := range ids {
			_, _ = pool.Exec(context.Background(), `DELETE FROM clusters WHERE id = $1`, id)
		}
	})
	rec := ClusterRecord{ID: ids[0], Name: name, APIServerURL: "https://203.0.113.10:6443", AuthType: "token", AuthData: []byte("t")}
	if err := s.Create(ctx, rec); err != nil {
		t.Fatalf("first create: %v", err)
	}
	rec.ID = ids[1]
	if err := s.Create(ctx, rec); !errors.Is(err, ErrClusterNameTaken) {
		t.Fatalf("duplicate name: got %v, want ErrClusterNameTaken", err)
	}

	if err := s.Delete(ctx, ids[1]); !errors.Is(err, ErrClusterNotFound) {
		t.Fatalf("missing id: got %v, want ErrClusterNotFound", err)
	}
	if err := s.Delete(ctx, ids[0]); err != nil {
		t.Fatalf("delete: %v", err)
	}
}
