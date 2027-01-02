package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
)

// migrate runs all pending database migrations using embedded SQL files.
func (db *DB) migrate(ctx context.Context, connString string) error {
	// The migrator's blocking advisory lock can hold a snapshot needed by
	// CREATE INDEX CONCURRENTLY on a peer. Serialize *before* constructing
	// the driver. Contenders finish each query and sleep outside a transaction.
	// The lock must live on the exact session executing DDL. A separate
	// coordinator could time out while a long index build is still active.
	u, err := url.Parse(connString)
	if err != nil {
		return errors.New("invalid migration URL")
	}
	for key := range u.Query() {
		if strings.HasPrefix(key, "x-") {
			return errors.New("custom migration URL parameters are unsupported on the application pool")
		}
	}
	owner, err := sql.Open("postgres", connString)
	if err != nil {
		return fmt.Errorf("opening migration database: %w", err)
	}
	defer owner.Close()
	owner.SetMaxIdleConns(0)
	conn, err := owner.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquiring migration coordinator: %w", err)
	}
	defer conn.Close()
	for {
		var acquired bool
		err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtext('kubecenter'),hashtext('schema_migrations'))").Scan(&acquired)
		if err != nil {
			return fmt.Errorf("coordinating migration startup: %w", err)
		}
		if acquired {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}

	source, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		return fmt.Errorf("creating migration source: %w", err)
	}

	// Preserve the URL driver's lock namespace, including the leading slash.
	driver, err := postgres.WithConnection(ctx, conn, &postgres.Config{DatabaseName: u.Path})
	if err != nil {
		return fmt.Errorf("opening migration driver: %w", err)
	}
	m, err := migrate.NewWithInstance("iofs", source, "postgres", driver)
	if err != nil {
		return fmt.Errorf("creating migrator: %w", err)
	}
	defer m.Close()

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("applying migrations: %w", err)
	}

	version, dirty, err := m.Version()
	if err != nil {
		return fmt.Errorf("verifying migrated schema: %w", err)
	}
	if dirty {
		return fmt.Errorf("database schema is in dirty state at version %d — manual intervention required (run migrate force)", version)
	}
	db.logger.Info("database migrations applied", "version", version)

	return nil
}
