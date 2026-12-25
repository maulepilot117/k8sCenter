package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// ClaimAIProbe admits a synchronous, single-attempt interactive job. Take a
// normal shared/interactive slot and set the deadline to the lease expiry.
// A crash may leave an uncertain charge but can never schedule a retry.
func (s *AIStore) ClaimAIProbe(ctx context.Context, id string, q contract.Scope) (contract.Lease, error) {
	var lease contract.Lease
	if !validBudgetID(id) || q.InvestigationID != id || !contract.ValidBudgetScope(q, time.Now()) {
		return lease, contract.ErrInvalidJob
	}
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		if err = lockAdmission(ctx, tx); err != nil {
			return err
		}
		if err = expireJobs(ctx, tx); err != nil {
			return err
		}
		var used, room bool
		var deadline time.Time
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_job_requests WHERE request_id=$1),
   EXISTS(SELECT FROM ai_pool_slots p WHERE p.pool IN ('shared','interactive')
    AND p.capacity > (SELECT count(*) FROM ai_jobs j WHERE j.status='running'
    AND j.lease_until>clock_timestamp() AND (p.pool='shared' OR j.pool=p.pool))),
    least(clock_timestamp()+$2::interval,$3::timestamptz)`, id, contract.LeaseDuration, q.ExpiresAt).Scan(&used, &room, &deadline)
		if err != nil {
			return err
		}
		if used {
			return contract.ErrConsentRequired
		}
		if !room {
			return contract.ErrQueueFull
		}
		if err = queueRoom(ctx, tx); err != nil {
			return err
		}
		j := contract.Job{ID: id, Scope: q, Pool: "interactive", InputRef: "model-probe", Deadline: deadline.UTC()}
		raw, err := json.Marshal(storedJob{Job: j})
		if err != nil || len(raw) > 64<<10 {
			return contract.ErrInvalidJob
		}
		ciphertext, version, err := ring.seal(jobBinding(q.ActorID, id), raw)
		if err != nil {
			return err
		}
		lease = contract.Lease{JobID: id, WorkerID: "model-probe", Epoch: 1, ExpiresAt: j.Deadline}
		fingerprint := sha256.Sum256(raw)
		_, err = tx.Exec(ctx, `WITH job AS (
    INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,ciphertext,key_version,worker_id,epoch,lease_until,retries)
    VALUES ($1,$2,'interactive','running',$3,$4,$5,$6,1,$3,2) RETURNING id)
    INSERT INTO ai_job_requests(request_id,job_id,fingerprint) SELECT id,id,$7 FROM job`, id, q.ActorID, j.Deadline, ciphertext, version, lease.WorkerID, fingerprint[:])
		return err
	})
	if err != nil {
		return contract.Lease{}, err
	}
	return lease, nil
}

// SaveAIProbe accepts no browser-supplied report. Require a settled successful
// probe for this scope and fence registration, grant, agent and credential
// changes in the transaction that closes the lease. Only a new observation
// may fill missing capabilities, never overwrite a newer operator report.
func (s *AIStore) SaveAIProbe(ctx context.Context, l contract.Lease, c contract.Consent, limit int64, usage bool) error {
	q := c.Scope
	if limit <= 0 || c.ID != l.JobID || c.JobID != l.JobID || !c.Strict || c.Purpose != "probe" || l.WorkerID != "model-probe" {
		return contract.ErrDispatchDenied
	}
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		if _, err := s.registration(ctx, tx, q.ClusterID, true); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `SELECT 1 FROM ai_connections c JOIN ai_credentials k ON k.connection_id=c.id AND k.connection_revision=c.revision
    JOIN ai_agents a ON a.id=$3 JOIN ai_agent_revisions v ON v.agent_id=a.id AND v.revision=$4
    WHERE c.id=$1 AND c.revision=$2 AND c.shared AND NOT c.revoked AND a.active>=v.revision
    AND a.disable_epoch=v.disable_epoch AND v.state='published' FOR SHARE OF c,k,a`, q.RouteID, q.RouteRev, q.AgentID, q.AgentRev)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrDispatchDenied
		}
		saved, err := s.loadConsent(ctx, tx, q.ActorID, c.ID)
		if err != nil {
			return err
		}
		if !matchConsent(saved, c) {
			return contract.ErrDispatchDenied
		}
		if err = s.checkConsentGrant(ctx, tx, saved); err != nil {
			return err
		}
		tag, err = tx.Exec(ctx, `INSERT INTO ai_models(connection_id,connection_revision,model,observed_at,streaming,context_limit,usage_support)
    SELECT $1,$2,$3,d.completed_at,true,$4,CASE WHEN $5 THEN true END
    FROM ai_dispatches d JOIN ai_jobs j ON j.id=d.consent_id
    WHERE d.consent_id=$6 AND d.outcome='success' AND d.epoch=j.epoch AND j.attempt_id IS NULL
    ON CONFLICT(connection_id,model) DO UPDATE SET observed_at=excluded.observed_at,streaming=true,
      context_limit=least(ai_models.context_limit,excluded.context_limit),
      usage_support=coalesce(excluded.usage_support,ai_models.usage_support)
    WHERE ai_models.connection_revision=excluded.connection_revision
      AND ai_models.observed_at<(SELECT created_at FROM ai_jobs WHERE id=$6)
      AND ai_models.streaming IS DISTINCT FROM false`, q.RouteID, q.RouteRev, q.Model, limit, usage, c.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		tag, err = tx.Exec(ctx, `UPDATE ai_jobs SET status='completed',worker_id=NULL,lease_until=NULL WHERE `+liveJob+` AND $4::timestamptz>clock_timestamp()`, l.JobID, l.WorkerID, l.Epoch, saved.ExpiresAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrLeaseLost
		}
		return nil
	})
}
