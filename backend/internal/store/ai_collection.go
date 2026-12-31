package store

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func RollbackAICollectionMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 58, "migrations/000058_ai_collection.down.sql")
}

// PutMonitor holds the definition lock. A revision change invalidates the
// previous cursor even when only the owner or approval has changed.
func recordSchedule(ctx context.Context, tx pgx.Tx, m contract.Monitor) error {
	if m.Revision > 1 {
		if _, err := tx.Exec(ctx, "DELETE FROM ai_monitor_windows WHERE monitor_id=$1", m.ID); err != nil {
			return err
		}
	}
	rule := m.Config.Collection
	if rule != nil || m.Config.Delivery.Incident {
		if _, err := tx.Exec(ctx, "UPDATE ai_monitors SET requires_collection=true WHERE id=$1", m.ID); err != nil {
			return err
		}
	}
	if rule == nil || m.State != "active" {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO ai_monitor_windows(monitor_id,revision,interval_seconds,next_at)
 SELECT $1,$2,$3,date_bin($3::int*interval '1 second',clock_timestamp(),'epoch'::timestamptz)+$3::int*interval '1 second'`, m.ID, m.Revision, rule.IntervalSeconds)
	return err
}

// ClaimCollection atomically advances past all missed boundaries, returning
// only the newest. The (monitor, revision) pair identifies the pinned stream.
// Crashes may skip a window, but cannot cause a second collection of it.
func (s *AIStore) ClaimCollection(ctx context.Context, now time.Time) (contract.MonitorWindow, error) {
	var w contract.MonitorWindow
	var oldest time.Time
	err := s.db.Pool.QueryRow(ctx, `WITH due AS (
 SELECT monitor_id,next_at, date_bin(interval_seconds*interval '1 second',$1::timestamptz,'epoch'::timestamptz) AS boundary
 FROM ai_monitor_windows WHERE next_at <= $1
 AND EXISTS(SELECT FROM ai_pause WHERE singleton AND NOT paused FOR SHARE) ORDER BY next_at,monitor_id LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE ai_monitor_windows w SET window_end=due.boundary,next_at=due.boundary+w.interval_seconds*interval '1 second',result='collecting'
 FROM due WHERE w.monitor_id=due.monitor_id AND w.next_at <= due.boundary
 RETURNING w.monitor_id::text,w.revision,w.activated_at,w.window_end,due.next_at`, now.UTC()).Scan(&w.ID, &w.Revision, &w.Start, &w.End, &oldest)
	if errors.Is(err, pgx.ErrNoRows) {
		return w, contract.ErrNoJob
	}
	if err == nil && now.Sub(oldest) > 5*time.Second {
		slog.Info("monitor collection backlog", "oldest_claimable_age_seconds", now.Sub(oldest).Seconds())
	}
	w.Start, w.End = w.Start.UTC(), w.End.UTC()
	return w, err
}

func (s *AIStore) SetCollectionResult(ctx context.Context, w contract.MonitorWindow, result string) error {
	_, err := s.db.Pool.Exec(ctx, `UPDATE ai_monitor_windows SET result=$4
 WHERE monitor_id=$1 AND revision=$2 AND window_end=$3 AND result='collecting'`, w.ID, w.Revision, w.End, result)
	return err
}

func (s *AIStore) CollectionStatus(ctx context.Context, id string, rev int64) (contract.CollectionStatus, error) {
	var status contract.CollectionStatus
	err := s.db.Pool.QueryRow(ctx, `SELECT next_at,window_end,result FROM ai_monitor_windows WHERE monitor_id=$1 AND revision=$2`, id, rev).Scan(&status.NextAt, &status.WindowEnd, &status.Result)
	if errors.Is(err, pgx.ErrNoRows) {
		return status, contract.ErrNoJob
	}
	return status, err
}
