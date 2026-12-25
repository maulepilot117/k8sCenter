package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// CreateMonitorIncident opens an empty, owner-only local incident. No finding,
// target or event is copied into the incident's potentially shareable fields.
// The receipt belongs to the run, so deletion cannot re-arm a delivered event.
// A zero UUID means no new delivery was claimed.
func (s *AIStore) CreateMonitorIncident(ctx context.Context, m contract.Monitor, job string, days int) (uuid.UUID, error) {
	rule := m.Config.Delivery
	if !rule.Incident || !rule.Valid() || m.ClusterID != "local" || m.Config.Audience != "owner" ||
		m.State != "active" || m.OwnerID == "" || (rule.RecipientID != "" && m.OwnerID != rule.RecipientID) {
		return uuid.Nil, contract.ErrDispatchDenied
	}
	var id uuid.UUID
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		// Serialize against edits and disablement before taking a receipt.
		tag, err := tx.Exec(ctx, `SELECT FROM ai_monitors WHERE id=$1 AND revision=$2 AND state='active'
			AND cluster_id='local' AND owner_id=$3
			AND EXISTS(SELECT FROM ai_pause WHERE singleton AND NOT paused FOR SHARE)
			FOR SHARE`, m.ID, m.Revision, m.OwnerID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrDispatchDenied
		}
		err = tx.QueryRow(ctx, `WITH claimed AS (
			UPDATE ai_monitor_runs r SET incident_id=gen_random_uuid()
			FROM ai_jobs j
			WHERE r.job_id=$1 AND r.monitor_id=$2 AND r.revision=$3 AND r.incident_id IS NULL
				AND r.ciphertext IS NOT NULL AND (NOT r.held OR r.approved)
				AND j.id=r.job_id AND j.owner_id=$4 AND j.status='completed' AND j.deadline>clock_timestamp()
			RETURNING r.incident_id,r.created_at
		)
		INSERT INTO incidents(id,owner_id,cluster_id,title,window_start,retention_days_at_capture)
		SELECT incident_id,$4,'local','Monitor incident',created_at,$5 FROM claimed
		RETURNING id`, job, m.ID, m.Revision, m.OwnerID, ClampIncidentRetentionDays(days)).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	if err != nil {
		return uuid.Nil, err
	}
	return id, nil
}
