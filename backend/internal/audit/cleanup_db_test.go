package audit_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/store"
)

// Cleanup deletes every expired row across several batches and keeps the
// rest. Uses the KUBECENTER_TEST_DATABASE_URL gate the store tests use.
func TestPostgresStore_CleanupDeletesAcrossBatches(t *testing.T) {
	conn := strings.TrimSpace(os.Getenv("KUBECENTER_TEST_DATABASE_URL"))
	if conn == "" {
		t.Skip("KUBECENTER_TEST_DATABASE_URL is not set; skipping PostgreSQL-backed test")
	}
	ctx := t.Context()
	db, err := store.New(ctx, conn, 0, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("migrating test database: %v", err)
	}
	db.Close()
	pool, err := pgxpool.New(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	user := "cleanup-test-" + t.Name() + time.Now().Format("150405.000000")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM audit_logs WHERE "user" = $1`, user)
	})
	// 12001 expired rows span three 5000-row batches; 3 fresh rows stay.
	if _, err := pool.Exec(ctx, `
		INSERT INTO audit_logs (timestamp, cluster_id, "user", source_ip, action, result)
		SELECT NOW() - INTERVAL '3 days', 'local', $1, '127.0.0.1', 'test', 'success'
		  FROM generate_series(1, 12001)
		UNION ALL
		SELECT NOW(), 'local', $1, '127.0.0.1', 'test', 'success'
		  FROM generate_series(1, 3)`, user); err != nil {
		t.Fatal(err)
	}

	deleted, err := audit.NewPostgresStore(pool).Cleanup(ctx, 1)
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if deleted < 12001 {
		t.Errorf("deleted = %d; want at least the 12001 expired rows", deleted)
	}
	var left int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE "user" = $1`, user).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 3 {
		t.Errorf("rows left = %d; want the 3 fresh ones", left)
	}
}

// Rows written in the same instant must page in one order: without a
// tie-break a row can show on two pages and another on none.
func TestPostgresStore_QueryPagesTiesExactlyOnce(t *testing.T) {
	conn := strings.TrimSpace(os.Getenv("KUBECENTER_TEST_DATABASE_URL"))
	if conn == "" {
		t.Skip("KUBECENTER_TEST_DATABASE_URL is not set; skipping PostgreSQL-backed test")
	}
	ctx := t.Context()
	db, err := store.New(ctx, conn, 0, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("migrating test database: %v", err)
	}
	db.Close()
	pool, err := pgxpool.New(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	user := "paging-test-" + time.Now().Format("150405.000000")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM audit_logs WHERE "user" = $1`, user)
	})
	const rows = 200
	if _, err := pool.Exec(ctx, `
		INSERT INTO audit_logs (timestamp, cluster_id, "user", source_ip, action, result, detail)
		SELECT '2026-01-01T00:00:00Z', 'local', $1, '127.0.0.1', 'test', 'success', g::text
		  FROM generate_series(1, $2::int) AS g`, user, rows); err != nil {
		t.Fatal(err)
	}

	s := audit.NewPostgresStore(pool)
	seen := map[string]int{}
	for page := 1; page <= rows/7+1; page++ {
		entries, _, err := s.Query(ctx, audit.QueryParams{User: user, Page: page, PageSize: 7})
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for _, e := range entries {
			seen[e.Detail]++
		}
	}
	if len(seen) != rows {
		t.Errorf("paging returned %d distinct rows; want %d", len(seen), rows)
	}
	for d, n := range seen {
		if n != 1 {
			t.Errorf("row %s returned on %d pages", d, n)
		}
	}
}
