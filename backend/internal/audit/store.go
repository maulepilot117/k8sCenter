package audit

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kubecenter/kubecenter/internal/retention"
	"github.com/kubecenter/kubecenter/internal/seek"
)

// PostgresStore provides persistent audit log storage backed by PostgreSQL.
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore creates an audit store using an existing connection pool.
// The audit_logs table must already exist (created by store.DB migrations).
func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool}
}

// Insert writes an audit entry to the database.
func (s *PostgresStore) Insert(ctx context.Context, e Entry) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO audit_logs (timestamp, cluster_id, "user", source_ip, action, resource_kind, resource_namespace, resource_name, result, detail)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		e.Timestamp.UTC(), e.ClusterID, e.User, e.SourceIP, string(e.Action),
		e.ResourceKind, e.ResourceNamespace, e.ResourceName,
		string(e.Result), e.Detail,
	)
	if err != nil {
		return fmt.Errorf("inserting audit entry: %w", err)
	}
	return nil
}

// Query returns audit entries matching the given filters with pagination.
// Returns entries, total count, and error.
func (s *PostgresStore) Query(ctx context.Context, params QueryParams) ([]Entry, int, error) {
	params.Normalize()

	var conditions []string
	var args []any
	argIdx := 1

	if params.User != "" {
		conditions = append(conditions, fmt.Sprintf(`"user" = $%d`, argIdx))
		args = append(args, params.User)
		argIdx++
	}
	if params.Action != "" {
		conditions = append(conditions, fmt.Sprintf("action = $%d", argIdx))
		args = append(args, params.Action)
		argIdx++
	}
	if params.ResourceKind != "" {
		conditions = append(conditions, fmt.Sprintf("resource_kind = $%d", argIdx))
		args = append(args, params.ResourceKind)
		argIdx++
	}
	if params.Namespace != "" {
		conditions = append(conditions, fmt.Sprintf("resource_namespace = $%d", argIdx))
		args = append(args, params.Namespace)
		argIdx++
	}
	if !params.Since.IsZero() {
		conditions = append(conditions, fmt.Sprintf("timestamp >= $%d", argIdx))
		args = append(args, params.Since.UTC())
		argIdx++
	}
	if !params.Until.IsZero() {
		conditions = append(conditions, fmt.Sprintf("timestamp <= $%d", argIdx))
		args = append(args, params.Until.UTC())
		argIdx++
	}

	limit, offset := params.PageSize, params.Offset()
	if page := params.Cursor; page != nil {
		page.Next = ""
		limit++
		offset = 0
		if page.ID != "" {
			id, err := strconv.ParseInt(page.ID, 10, 64)
			if err != nil {
				return nil, 0, err
			}
			conditions = append(conditions, fmt.Sprintf("(timestamp,id) < ($%d,$%d)", argIdx, argIdx+1))
			args = append(args, page.Time, id)
			argIdx += 2
		}
	}
	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	// Get total count
	var total int
	if params.Cursor == nil {
		countQuery := `SELECT COUNT(*) FROM audit_logs ` + whereClause
		if err := s.pool.QueryRow(ctx, countQuery, args...).Scan(&total); err != nil {
			return nil, 0, fmt.Errorf("counting audit entries: %w", err)
		}

	}
	// Get paginated results (newest first). id breaks timestamp ties, so rows
	// written in the same instant keep one order and no page repeats or
	// skips one.
	dataQuery := fmt.Sprintf(
		`SELECT id, timestamp, cluster_id, "user", source_ip, action, resource_kind, resource_namespace, resource_name, result, detail
		 FROM audit_logs %s ORDER BY timestamp DESC, id DESC LIMIT $%d OFFSET $%d`,
		whereClause, argIdx, argIdx+1,
	)
	dataArgs := make([]any, 0, len(args)+2)
	dataArgs = append(dataArgs, args...)
	dataArgs = append(dataArgs, limit, offset)

	rows, err := s.pool.Query(ctx, dataQuery, dataArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying audit entries: %w", err)
	}
	defer rows.Close()

	var entries []Entry
	var id int64
	for rows.Next() {
		if params.Cursor != nil && len(entries) == params.PageSize {
			params.Cursor.Next = seek.Encode(entries[len(entries)-1].Timestamp, strconv.FormatInt(id, 10))
			break
		}
		var e Entry
		var action, result string
		if err := rows.Scan(&id, &e.Timestamp, &e.ClusterID, &e.User, &e.SourceIP, &action,
			&e.ResourceKind, &e.ResourceNamespace, &e.ResourceName, &result, &e.Detail); err != nil {
			return nil, 0, fmt.Errorf("scanning audit entry: %w", err)
		}
		e.Action = Action(action)
		e.Result = Result(result)
		entries = append(entries, e)
	}

	return entries, total, rows.Err()
}

// cleanupBatchSize is the number of rows one Cleanup statement deletes, so a
// months-long backlog never holds one long transaction.
const cleanupBatchSize = 5000

// cleanupTimeout bounds one whole Cleanup run.
const cleanupTimeout = 5 * time.Minute

// Cleanup deletes audit entries older than the given number of days, in
// batches. Returns the number of deleted rows. Rejects retentionDays < 1.
func (s *PostgresStore) Cleanup(ctx context.Context, retentionDays int) (int64, error) {
	if retentionDays < 1 {
		return 0, fmt.Errorf("retentionDays must be >= 1, got %d", retentionDays)
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays)
	// Concurrent replicas claim disjoint batches. Each statement releases
	// its row locks before the pause, without a dedicated leader connection.
	return retention.Sweep(ctx, s.pool,
		`DELETE FROM audit_logs WHERE id IN (
            SELECT id FROM audit_logs WHERE timestamp < $1 ORDER BY timestamp LIMIT $2 FOR UPDATE SKIP LOCKED)`,
		cutoff, cleanupBatchSize)
}
