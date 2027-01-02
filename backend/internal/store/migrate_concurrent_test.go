package store

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestConcurrentHubMigrations(t *testing.T) {
	base := migrationTestBaseURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	owner, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(context.Background())
	name := "kc_start_" + randomSuffix(t)
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err = owner.Exec(ctx, "CREATE DATABASE "+quoted); err != nil {
		if !testDatabaseRequired(os.LookupEnv) {
			t.Skipf("requires CREATEDB: %v", err)
		}
		t.Fatal(err)
	}
	defer func() {
		if _, err := owner.Exec(context.Background(), "DROP DATABASE "+quoted+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	}()
	dsn := withDatabase(t, base, name)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := make(chan struct{})
	done := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			db, err := New(ctx, dsn, 4, 1, logger)
			if err == nil {
				var clean bool
				err = db.Pool.QueryRow(ctx, "SELECT version>=75 AND NOT dirty FROM schema_migrations").Scan(&clean)
				if err == nil && !clean {
					t.Error("incomplete schema at startup")
				}
				db.Close()
			}
			done <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}

	// Stall the next startup on the version table. Verify the actual waiting
	// database backend holds the two-key gate, not a separate idle session.
	blocker, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close(context.Background())
	tx, err := blocker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, "LOCK TABLE schema_migrations IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	go func() { done <- (&DB{logger: logger}).migrate(ctx, dsn) }()
	limit := time.Now().Add(10 * time.Second)
	var holds bool
	for !holds && time.Now().Before(limit) {
		err = tx.QueryRow(ctx, `SELECT EXISTS (
		  SELECT FROM pg_locks waiting JOIN pg_locks gate USING(pid)
		  WHERE waiting.relation='schema_migrations'::regclass AND NOT waiting.granted
		    AND gate.locktype='advisory' AND gate.objsubid=2 AND gate.granted
		    AND gate.classid=hashtext('kubecenter')::oid AND gate.objid=hashtext('schema_migrations')::oid
		    AND gate.database=(SELECT oid FROM pg_database WHERE datname=current_database())
		)`).Scan(&holds)
		if err != nil {
			t.Fatal(err)
		}
		if !holds {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !holds {
		t.Fatal("migration session did not hold startup gate")
	}
}
