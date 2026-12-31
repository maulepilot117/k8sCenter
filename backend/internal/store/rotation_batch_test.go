package store

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestKnowledgeRotationBatchLocksAndRollsBack(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	m := knowledgeFixture(t, s)
	// Cross a chunk boundary. Corrupt the final body's ciphertext so the
	// first chunk has already been rewritten when authentication fails.
	for range 9 {
		m.ID = uuid.NewString()
		if _, err := s.PutKnowledge(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rot, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	pool := s.db.Pool
	if _, err := pool.Exec(ctx, `UPDATE ai_knowledge_content SET ciphertext=repeat('x',64)::bytea WHERE id=(SELECT id FROM ai_knowledge ORDER BY id DESC LIMIT 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := rot.RewrapJobs(ctx, 9); !errors.Is(err, errAIRecord) {
		t.Fatalf("rotation should have failed authentication: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ai_knowledge k JOIN ai_knowledge_content b USING(id)
 WHERE k.key_version=1 AND b.key_version=1 AND k.revision=1`).Scan(&n); err != nil || n != 9 {
		t.Fatalf("partial rotation: %d intact versions, %v", n, err)
	}

	ring, err := rot.keyring()
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if n, err := rewrapKnowledge(ctx, tx, ring, 8); err != nil || n != 8 {
		t.Fatal(n, err)
	}
	// A concurrent correction must not see a half-rotated pair. NOWAIT
	// proves the selected rows remain locked until the outer transaction ends.
	for _, query := range []string{
		`SELECT id FROM ai_knowledge ORDER BY id LIMIT 1 FOR UPDATE NOWAIT`,
		`SELECT id FROM ai_knowledge_content ORDER BY id LIMIT 1 FOR UPDATE NOWAIT`,
	} {
		if _, err := pool.Exec(ctx, query); !isPgError(err, "55P03") {
			t.Fatalf("missing rotation lock: %v", err)
		}
	}
}
