package store

import (
	"context"
	"errors"
	"net/url"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/jackc/pgx/v5"
)

// RollbackAIPolicyMigration is the offline 45 -> 44 maintenance command.
// golang-migrate commits its dirty marker before running a down file. Instead,
// commit the version change and the locked, conditional DDL in one transaction.
func RollbackAIPolicyMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 45, "migrations/000045_ai_policy.down.sql")
}

// RollbackAIAuditMigration only permits an empty history and untouched settings.
func RollbackAIAuditMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 46, "migrations/000046_ai_audit.down.sql")
}

// RollbackAIConnectionsMigration requires empty connection state and no retained connection events.
func RollbackAIConnectionsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 47, "migrations/000047_ai_connections.down.sql")
}

// RollbackAIUsageMigration requires empty budget and reservation tables.
func RollbackAIUsageMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 48, "migrations/000048_ai_usage.down.sql")
}

// RollbackAIJobsMigration requires empty job and event tables and the default pool configuration.
func RollbackAIJobsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 49, "migrations/000049_ai_jobs.down.sql")
}

// RollbackAIAnalysisMigration keeps annotated knowledge and specialist history intact.
func RollbackAIAnalysisMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 61, "migrations/000061_ai_analysis.down.sql")
}

func RollbackAIAgentsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 51, "migrations/000051_ai_agents.down.sql")
}

func RollbackAISettingsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 52, "migrations/000052_ai_settings.down.sql")
}

// RollbackAIConsentMigration preserves all transfer records and related audit events.
func RollbackAIConsentMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 50, "migrations/000050_ai_consent.down.sql")
}

func rollbackAI(ctx context.Context, databaseURL string, from int64, file string) error {
	u, err := url.Parse(databaseURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || len(u.Path) < 2 {
		return errors.New("provide an explicit PostgreSQL URL including the database name")
	}
	down, err := migrationsFS.ReadFile(file)
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		// Parse errors can include credentials from the supplied URL.
		return errors.New("cannot connect to the rollback database")
	}
	defer conn.Close(context.Background())

	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		// Match the advisory lock used by golang-migrate's PostgreSQL URL driver.
		var schema string
		if err := tx.QueryRow(ctx, "SELECT pg_catalog.current_schema()").Scan(&schema); err != nil {
			return err
		}
		// The down file uses unqualified names. Keep every lookup in the
		// migration schema, even when search_path includes other installations.
		if _, err := tx.Exec(ctx, "SELECT pg_catalog.set_config('search_path', pg_catalog.quote_ident($1), true)", schema); err != nil {
			return err
		}
		lockID, err := database.GenerateAdvisoryLockId(u.Path, schema, "schema_migrations")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1::text::bigint)", lockID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "LOCK TABLE schema_migrations IN ACCESS EXCLUSIVE MODE"); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE schema_migrations SET version = version - 1
			WHERE version = $1 AND NOT dirty AND (SELECT count(*) FROM schema_migrations) = 1`, from)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("rollback requires exactly one clean schema_migrations row at the requested version")
		}
		_, err = tx.Exec(ctx, string(down))
		return err
	})
}

// RollbackAIThreadsMigration refuses to discard private threads or incompatible audit history.
func RollbackAIThreadsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 53, "migrations/000053_ai_threads.down.sql")
}

// RollbackAIPlansMigration refuses to discard previews, approvals or Deployment agent history.
func RollbackAIPlansMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 54, "migrations/000054_ai_plans.down.sql")
}

// RollbackAIRunLimitsMigration preserves active waits and automatic consent history.
func RollbackAIRunLimitsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 65, "migrations/000065_ai_run_limits.down.sql")
}

// RollbackAIModelAccessMigration preserves model choices and their consent history.
func RollbackAIModelAccessMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 66, "migrations/000066_ai_model_access.down.sql")
}

// RollbackAIAccessTransitionMigration refuses to discard reviews or audit evidence.
func RollbackAIAccessTransitionMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 67, "migrations/000067_ai_access_transition.down.sql")
}

// RollbackAIScaleApprovalMigration refuses to discard receipt session bindings.
func RollbackAIScaleApprovalMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 68, "migrations/000068_ai_scale_approval.down.sql")
}
