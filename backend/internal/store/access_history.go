package store

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/access"
	"time"
)

type AccessChange struct {
	Actor       string        `json:"actor"`
	Revision    int64         `json:"revision"`
	CommittedAt time.Time     `json:"committedAt"`
	Review      access.Review `json:"review"`
}

func (s *AccessStore) PendingTargets(ctx context.Context) ([]PendingTarget, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,name,display_name,api_server_url,created_at,expires_at,status
	FROM pending_cluster_targets WHERE status='pending' AND expires_at>clock_timestamp()
	ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (PendingTarget, error) {
		var t PendingTarget
		err := row.Scan(&t.ID, &t.Name, &t.DisplayName, &t.APIServerURL, &t.Generation, &t.ExpiresAt, &t.Status)
		t.Generation = t.Generation.UTC()
		t.ExpiresAt = t.ExpiresAt.UTC()
		return t, err
	})
}

func (s *AccessStore) AccessHistory(ctx context.Context, revision int64, offset int) ([]AccessChange, int, error) {
	var count int
	if err := s.pool.QueryRow(ctx, "SELECT count(*) FROM access_changes WHERE revision<=$1", revision).Scan(&count); err != nil {
		return nil, 0, err
	}
	rows, err := s.pool.Query(ctx, `SELECT actor,revision,committed_at,review FROM access_changes
 WHERE revision<=$1 ORDER BY revision DESC LIMIT 200 OFFSET $2`, revision, offset)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[AccessChange])
	return items, count, err
}
