package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
)

func RollbackAISimulationMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 64, "migrations/000064_ai_simulations.down.sql")
}

// PurgeSimulations returns true when another pass may be needed soon.
// Expiry is measured from recording, independent of the replay timestamp.
func (s *AIStore) PurgeSimulations(ctx context.Context) (bool, error) {
	const batch = 256
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tag, err := s.db.Pool.Exec(ctx, `DELETE FROM ai_simulations WHERE id IN (
		SELECT id FROM ai_simulations WHERE created_at<=statement_timestamp()-interval '720 hours'
		ORDER BY created_at,id LIMIT $1 FOR UPDATE SKIP LOCKED)`, batch)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == batch {
		return true, nil
	}
	// A short batch can still leave expired rows locked by key rotation.
	var more bool
	err = s.db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_simulations
		WHERE created_at<=statement_timestamp()-interval '720 hours')`).Scan(&more)
	return more, err
}

// Keep the registration and monitor identity inside the authenticated snapshot.
// Reassignment and cluster removal must not change the meaning of prior trials.
type simulationSnapshot struct {
	MonitorID, ClusterID, BindingID, Generation string
	Trial                                       remediation.Trial
}

// RecordSimulation appends one replay under its audit operation ID. InspectMonitor
// provides live authorization. Recheck the persisted pins and pause after waiting
// for competing writers, and never accept a caller-supplied verdict.
func (s *AIStore) RecordSimulation(ctx context.Context, m contract.Monitor, trial remediation.Trial, trialID string) error {
	r, q := trial.Rule, m.Pin
	if !validBudgetID(trialID) || !validBudgetID(m.ID) || !remediation.ValidScenario(r.Limits, trial.Observation, trial.AsOf) || trial.AsOf.After(time.Now()) {
		return contract.ErrInvalidJob
	}
	if m.State != "active" || m.OwnerID != q.ActorID || m.ClusterID != q.ClusterID ||
		r.IdentityID != m.Config.IdentityID || r.Namespace == "" || r.Name == "" || r.UID == "" || r.UID == "absent" ||
		!slices.Equal(strings.Split(m.Config.Target, "/"), []string{"apps", "v1", "deployments", r.Namespace, r.Name, r.UID}) ||
		!slices.Equal(q.Targets, []string{m.Config.Target}) {
		return contract.ErrConflict
	}
	trial.Verdict = remediation.Evaluate(r, trial.Observation, trial.AsOf)
	data, err := json.Marshal(simulationSnapshot{m.ID, m.ClusterID, q.BindingID, q.Generation, trial})
	if err != nil || len(data) > 16<<10 {
		return contract.ErrInvalidJob
	}
	defer clear(data)
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		if err := lockAdmission(ctx, tx); err != nil {
			return err
		}
		p, err := s.registration(ctx, tx, m.ClusterID, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConflict
		}
		if err != nil {
			return err
		}
		if p.BindingID != q.BindingID || p.Generation != q.Generation || p.Revision != q.PolicyRev {
			return contract.ErrConflict
		}

		var ciphertext []byte
		var version int
		var now time.Time
		err = tx.QueryRow(ctx, `SELECT ciphertext,key_version,clock_timestamp() FROM ai_monitors
			WHERE id=$1 AND owner_id=$2 AND cluster_id=$3 AND revision=$4 AND state='active'
			AND EXISTS(SELECT FROM ai_policies p JOIN ai_export_grants g ON g.policy_id=p.id
				WHERE p.binding_id=$5 AND g.id=$6 AND g.route_id=$7 AND g.route_revision=$8 AND g.expires_at>clock_timestamp())
			AND EXISTS(SELECT 1`+liveConnections+` AND c.id=$7::text::uuid AND c.revision=$8 AND c.shared AND k.connection_id IS NOT NULL)
			FOR UPDATE`, m.ID, m.OwnerID, m.ClusterID, m.Revision, q.BindingID, m.Config.GrantID, q.RouteID, q.RouteRev).Scan(&ciphertext, &version, &now)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConflict
		}
		if err != nil {
			return err
		}
		raw, err := openMonitorRecord(ring, RecordBinding{m.OwnerID, m.ID, "ai_monitors", m.Revision}, ciphertext, version)
		if err != nil {
			return err
		}
		defer clear(raw)
		var saved storedMonitor
		if json.Unmarshal(raw, &saved) != nil || saved.ID != m.ID || saved.OwnerID != m.OwnerID || saved.Revision != m.Revision ||
			saved.ClusterID != m.ClusterID || saved.State != m.State || saved.Config.IdentityID != r.IdentityID ||
			saved.Config.Target != m.Config.Target || saved.Config.GrantID != m.Config.GrantID ||
			!slices.Equal(saved.Groups, q.Groups) || !contract.SameScope(saved.Pin, q) || !contract.ValidBudgetScope(q, now) {
			return contract.ErrConflict
		}

		c, v, err := ring.seal(RecordBinding{m.OwnerID, trialID, "ai_simulations", m.Revision}, data)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO ai_simulations(id,owner_id,revision,ciphertext,key_version)
			VALUES($1,$2,$3,$4,$5)`, trialID, m.OwnerID, m.Revision, c, v)
		if isPgError(err, pgUniqueViolation) {
			return contract.ErrConflict
		}
		return err
	})
}
