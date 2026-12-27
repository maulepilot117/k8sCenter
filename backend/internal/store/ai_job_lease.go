package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Lock first. PostgreSQL can evaluate a WHERE predicate before waiting on
// a row lock. Check the database clock again in each subsequent mutation.
const liveJob = `id=$1 AND worker_id=$2 AND epoch=$3 AND status='running'
	AND lease_until>clock_timestamp() AND deadline>clock_timestamp()`

func lockLease(ctx context.Context, tx pgx.Tx, l contract.Lease) error {
	if !validBudgetID(l.JobID) || !validJobText(l.WorkerID) || l.Epoch < 1 {
		return contract.ErrLeaseLost
	}
	tag, err := tx.Exec(ctx, "SELECT 1 FROM ai_jobs WHERE "+liveJob+" FOR UPDATE", l.JobID, l.WorkerID, l.Epoch)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrLeaseLost
	}
	return nil
}

// CheckLease gates read-only worker actions. Each mutation checks the same
// predicate again under its own row lock. The grant cannot extend a lease.
func (s *AIStore) CheckLease(ctx context.Context, l contract.Lease) error {
	if !validBudgetID(l.JobID) || !validJobText(l.WorkerID) || l.Epoch < 1 {
		return contract.ErrLeaseLost
	}
	tag, err := s.db.Pool.Exec(ctx, "SELECT 1 FROM ai_jobs WHERE "+liveJob, l.JobID, l.WorkerID, l.Epoch)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrLeaseLost
	}
	return nil
}

func (s *AIStore) Renew(ctx context.Context, l contract.Lease) (contract.Lease, error) {
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx); err != nil {
			return err
		}
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `UPDATE ai_jobs SET lease_until=least(deadline,clock_timestamp()+$4::interval)
			WHERE `+liveJob+` RETURNING lease_until`, l.JobID, l.WorkerID, l.Epoch, contract.LeaseDuration).Scan(&l.ExpiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrLeaseLost
		}
		return err
	})
	if err != nil {
		return contract.Lease{}, err
	}
	l.ExpiresAt = l.ExpiresAt.UTC()
	return l, nil
}

// Append allocates and inserts the next sequence atomically. Encrypt both
// evidence IDs and filtered payload, binding the event to its exact position.
func (s *AIStore) Append(ctx context.Context, l contract.Lease, e contract.Event) (int64, error) {
	if e.JobID != l.JobID || e.Sequence != 0 || len(e.Payload) > 32<<10 || len(e.EvidenceIDs) > 128 {
		return 0, contract.ErrInvalidJob
	}
	switch e.Kind {
	case "progress", "delta", "citation", "consent", "state", "terminal":
	default:
		return 0, contract.ErrInvalidJob
	}
	for _, id := range e.EvidenceIDs {
		if !validJobText(id) {
			return 0, contract.ErrInvalidJob
		}
	}
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		var owner string
		if err := tx.QueryRow(ctx, "SELECT owner_id,sequence+1 FROM ai_jobs WHERE id=$1", l.JobID).Scan(&owner, &e.Sequence); err != nil {
			return err
		}
		raw, err := json.Marshal(e)
		if err != nil || len(raw) > 64<<10 {
			return contract.ErrInvalidJob
		}
		c, v, err := ring.seal(RecordBinding{owner, l.JobID, "ai_job_events", e.Sequence}, raw)
		if err != nil {
			return err
		}
		// Reserve room for a ten-digit key version when rotating the envelope.
		charge := len(c) + 10 - len(strconv.Itoa(v))
		tag, err := tx.Exec(ctx, `UPDATE ai_jobs SET sequence=sequence+1,event_bytes=event_bytes+$4
			WHERE `+liveJob+` AND sequence<4096 AND event_bytes+$4<=4194304`, l.JobID, l.WorkerID, l.Epoch, charge)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			if err := lockLease(ctx, tx, l); err != nil {
				return err
			}
			return contract.ErrQueueFull
		}
		_, err = tx.Exec(ctx, `INSERT INTO ai_job_events(job_id,sequence,ciphertext,key_version)
			VALUES($1,$2,$3,$4)`, l.JobID, e.Sequence, c, v)
		return err
	})
	if err != nil {
		return 0, err
	}
	return e.Sequence, nil
}

// Finish releases the slot. An ambiguous outcome is terminal for automatic
// scheduling. Only an explicitly paused read can be resumed by the backend.
func (s *AIStore) Finish(ctx context.Context, l contract.Lease, status string) error {
	switch status {
	case "waiting", "completed", "failed", "canceled", "uncertain":
	default:
		return contract.ErrInvalidJob
	}
	return s.transition(ctx, l, `UPDATE ai_jobs SET status=$4,worker_id=NULL,lease_until=NULL,
		waiting_since=CASE WHEN $4='waiting' AND pool='interactive' THEN clock_timestamp() END
		WHERE `+liveJob+`
		AND (attempt_id IS NULL OR $4='uncertain')
		AND (operation_id IS NULL OR $4<>'waiting')`, status)
}

func (s *AIStore) Resume(ctx context.Context, jobID string, epoch int64) error {
	if !validBudgetID(jobID) || epoch < 1 {
		return contract.ErrInvalidJob
	}
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx); err != nil {
			return err
		}
		if err := expireJobs(ctx, tx); err != nil {
			return err
		}
		return resumeJob(ctx, tx, jobID, epoch)
	})
}

// resumeJob runs under the queue admission lock after the expiry sweep.
func resumeJob(ctx context.Context, tx pgx.Tx, jobID string, epoch int64) error {
	var full bool
	if err := tx.QueryRow(ctx, "SELECT count(*)>=20 FROM ai_jobs WHERE status='queued'").Scan(&full); err != nil {
		return err
	}
	if full {
		return contract.ErrQueueFull
	}
	// The sweep skips locked rows. Lock first so a wait cannot expire between
	// evaluating the predicate and obtaining the row for the transition.
	tag, err := tx.Exec(ctx, `SELECT 1 FROM ai_jobs WHERE id=$1 AND epoch=$2 AND status='waiting'
		FOR UPDATE SKIP LOCKED`, jobID, epoch)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrInvalidJob
	}
	tag, err = tx.Exec(ctx, `UPDATE ai_jobs SET status='queued',waiting_since=NULL WHERE id=$1
			AND deadline>clock_timestamp() AND (`+liveWait+`) AND operation_id IS NULL AND attempt_id IS NULL`, jobID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrInvalidJob
	}
	return nil
}

func (s *AIStore) transition(ctx context.Context, l contract.Lease, query, value string) error {
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		return transitionLocked(ctx, tx, l, query, value)
	})
}

func transitionLocked(ctx context.Context, tx pgx.Tx, l contract.Lease, query, value string) error {
	tag, err := tx.Exec(ctx, query, l.JobID, l.WorkerID, l.Epoch, value)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		return contract.ErrInvalidJob
	}
	return nil
}

// MarkSubmitted must commit before sending a Kubernetes write. The operation
// ID survives worker loss for reconciliation, never for automatic replay.
func (s *AIStore) MarkSubmitted(ctx context.Context, l contract.Lease, operationID string) error {
	if !validBudgetID(operationID) {
		return contract.ErrInvalidJob
	}
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		j, err := s.readJob(ctx, tx, l)
		if err != nil {
			return err
		}
		if hasReadSelection(j.Scope) {
			return contract.ErrDispatchDenied
		}
		return transitionLocked(ctx, tx, l, `UPDATE ai_jobs SET operation_id=$4 WHERE `+liveJob+`
			AND operation_id IS NULL AND attempt_id IS NULL`, operationID)
	})
}

// BeginTransfer pins one pending PR05 reservation before any provider I/O.
// The live dispatch gate still has to check current consent, policy and RBAC.
func (s *AIStore) BeginTransfer(ctx context.Context, l contract.Lease, attemptID string) error {
	if !validBudgetID(attemptID) {
		return contract.ErrInvalidJob
	}
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		j, err := s.readJob(ctx, tx, l)
		if err != nil {
			return err
		}
		a := j.Scope
		if hasReadSelection(a) {
			return contract.ErrDispatchDenied
		}
		tag, err := tx.Exec(ctx, `SELECT 1 FROM ai_reservations WHERE attempt_id=$1 AND settled_at IS NULL
			AND actor_id=$2 AND cluster_id=$3 AND binding_id=$4 AND route_id=$5 AND route_revision=$6
			AND agent_id=$7 AND agent_revision=$8 AND model=$9 AND policy_revision=$10
			AND ($11::bigint=0 OR max_bytes<=$11) FOR UPDATE`,
			attemptID, a.ActorID, a.ClusterID, a.BindingID, a.RouteID, a.RouteRev, a.AgentID, a.AgentRev, a.Model, a.PolicyRev, a.MaxBytes)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrInvalidJob
		}
		tag, err = tx.Exec(ctx, `UPDATE ai_jobs SET attempt_id=$4 WHERE `+liveJob+`
			AND operation_id IS NULL AND attempt_id IS NULL`, l.JobID, l.WorkerID, l.Epoch, attemptID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrInvalidJob
		}
		return nil
	})
}

// CompleteTransfer is an explicit confirmation by the backend. Settlement
// alone never clears the marker. An unknown byte count keeps it fenced.
func (s *AIStore) CompleteTransfer(ctx context.Context, l contract.Lease, attemptID string) error {
	if !validBudgetID(attemptID) {
		return contract.ErrInvalidJob
	}
	return s.transition(ctx, l, `UPDATE ai_jobs SET attempt_id=NULL WHERE `+liveJob+` AND attempt_id=$4
		AND EXISTS(SELECT FROM ai_reservations WHERE attempt_id=$4 AND settled_at IS NOT NULL
			AND actual_bytes IS NOT NULL)`, attemptID)
}

// readJob authenticates the immutable input against its owner and row ID.
func (s *AIStore) readJob(ctx context.Context, tx pgx.Tx, l contract.Lease) (contract.Job, error) {
	var owner, pool string
	var version int
	var deadline time.Time
	var c []byte
	err := tx.QueryRow(ctx, "SELECT owner_id,pool,deadline,ciphertext,key_version FROM ai_jobs WHERE "+liveJob,
		l.JobID, l.WorkerID, l.Epoch).Scan(&owner, &pool, &deadline, &c, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.Job{}, contract.ErrLeaseLost
	}
	if err != nil {
		return contract.Job{}, err
	}
	j, err := s.decodeJob(owner, l.JobID, pool, deadline, c, version)
	if err != nil {
		return contract.Job{}, err
	}
	j.Status = "running"
	return j, nil
}

func (s *AIStore) decodeJob(owner, id, pool string, deadline time.Time, c []byte, version int) (contract.Job, error) {
	raw, err := s.Open(jobBinding(owner, id), c, version)
	if err != nil {
		return contract.Job{}, err
	}
	return validateJobPayload(owner, id, pool, deadline, raw)
}

func validateJobPayload(owner, id, pool string, deadline time.Time, raw []byte) (contract.Job, error) {
	var j storedJob
	if json.Unmarshal(raw, &j) != nil || j.ID != id || j.Scope.ActorID != owner || j.Pool != pool ||
		!j.Deadline.Truncate(time.Microsecond).Equal(deadline) {
		return contract.Job{}, errAIRecord
	}
	j.Scope.Groups = j.Groups
	return j.Job, nil
}
