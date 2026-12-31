package audit_test

import (
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/seek"
	"github.com/kubecenter/kubecenter/internal/store"
	"io"
	"log/slog"
	"os"
	"testing"
)

func TestSeekAuditTies(t *testing.T) {
	conn := os.Getenv("KUBECENTER_TEST_DATABASE_URL")
	if conn == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := t.Context()
	db, err := store.New(ctx, conn, 0, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	name := uuid.NewString()
	_, err = db.Pool.Exec(ctx, `INSERT INTO audit_logs(timestamp,cluster_id,"user",source_ip,action,result,detail) SELECT NOW(),'local',$1,'x','test','success',i::text FROM generate_series(1,5)i`, name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Pool.Exec(ctx, `DELETE FROM audit_logs WHERE "user"=$1`, name)
	s := audit.NewPostgresStore(db.Pool)
	token := "start"
	seen := map[string]bool{}
	for token != "" {
		p, err := seek.Parse(token, false)
		if err != nil {
			t.Fatal(err)
		}
		rows, total, err := s.Query(ctx, audit.QueryParams{User: name, Cursor: p, PageSize: 2})
		if err != nil || len(rows) > 2 || total != 0 {
			t.Fatal(rows, total, err)
		}
		for _, row := range rows {
			if seen[row.Detail] || row.User != name {
				t.Fatal("wrong page")
			}
			seen[row.Detail] = true
		}
		token = p.Next
	}
	if len(seen) != 5 {
		t.Fatal(seen)
	}
}
