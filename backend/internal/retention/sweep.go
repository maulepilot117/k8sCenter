// Package retention paces independently committed cleanup batches.
package retention

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

type executor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// Sweep uses one cutoff for the whole run. The pool releases its connection
// after each statement, so no lock or connection is held during a pause.
func Sweep(ctx context.Context, pool executor, stmt string, cutoff time.Time, batchSize int64) (int64, error) {
	const pause = 5 * time.Millisecond
	// Give foreground work a turn between deletes. Switch to catch-up after
	// at most a second of requested pauses, or as the caller's deadline nears.
	budget := time.Second
	deadline, bounded := ctx.Deadline()
	var total int64
	for {
		tag, err := pool.Exec(ctx, stmt, cutoff, batchSize)
		if err != nil {
			return total, fmt.Errorf("expired rows before %s may remain after deleting %d: %w", cutoff.UTC().Format(time.RFC3339), total, err)
		}
		n := tag.RowsAffected()
		total += n
		if n < batchSize {
			return total, nil
		}
		if budget <= 0 || (bounded && time.Until(deadline) < time.Second) {
			continue
		}
		select {
		case <-ctx.Done():
			return total, fmt.Errorf("expired rows before %s may remain after deleting %d: %w", cutoff.UTC().Format(time.RFC3339), total, ctx.Err())
		case <-time.After(pause):
			budget -= pause
		}
	}
}
