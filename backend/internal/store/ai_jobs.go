package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Use a fresh snapshot after every lock wait, irrespective of the role's
// default isolation level. Otherwise two waiters can see the same free slot.
func (s *AIStore) queueTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, fn)
}

const queueLockSQL = `SELECT pg_advisory_xact_lock(hashtext('kubecenter.ai_jobs'), 49)`

// Serialize admission, pool changes and renewals across all backend replicas.
// Take counts in a new READ COMMITTED snapshot after the lock. No network
// calls or worker computation take place inside this critical section.
func lockQueue(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, queueLockSQL)
	return err
}

// ConfigurePools replaces the shared ceiling or both dedicated ceilings.
// Drain current leases first so a profile switch cannot double capacity.
func (s *AIStore) ConfigurePools(ctx context.Context, shared, interactive, background int) error {
	if !(shared > 0 && shared <= 256 && interactive == 0 && background == 0 ||
		shared == 0 && interactive > 0 && interactive <= 256 && background > 0 && background <= 256) {
		return contract.ErrInvalidJob
	}
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx); err != nil {
			return err
		}
		// Restarting an unchanged backend must not drain active leases or
		// rewrite the installation-wide ceiling.
		var unchanged bool
		if err := tx.QueryRow(ctx, `SELECT
			coalesce(max(capacity) FILTER(WHERE pool='shared'),0)=$1 AND
			coalesce(max(capacity) FILTER(WHERE pool='interactive'),0)=$2 AND
			coalesce(max(capacity) FILTER(WHERE pool='background'),0)=$3
			FROM ai_pool_slots`, shared, interactive, background).Scan(&unchanged); err != nil {
			return err
		}
		if unchanged {
			return nil
		}
		if err := expireJobs(ctx, tx); err != nil {
			return err
		}
		// The new profile must still accommodate all unfinished jobs.
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER(WHERE status='running' AND lease_until>clock_timestamp())>0
			OR count(*)>20+$1 FROM ai_jobs WHERE status IN ('queued','running','waiting')`,
			shared+interactive+background).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return contract.ErrConflict
		}
		if _, err := tx.Exec(ctx, "DELETE FROM ai_pool_slots"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO ai_pool_slots SELECT * FROM
			(VALUES ('shared',$1::int),('interactive',$2::int),('background',$3::int)) AS limits(pool,n)
			WHERE n>0`, shared, interactive, background)
		return err
	})
}

// Match contract.ConsentLifetime independently of the immutable job deadline.
// Older writers did not timestamp pauses. Bound those waits by creation time.
const waitExpiry = `coalesce(waiting_since,created_at)+interval '15 minutes'`
const liveWait = `status<>'waiting' OR pool<>'interactive' OR ` + waitExpiry + `>clock_timestamp()`

// Abandoned reads can be reclaimed directly without creating a 21st queued
// job. Never retry a submitted write or an unconfirmed provider transfer.
func expireJobs(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `WITH ended AS (
		SELECT id FROM ai_jobs WHERE status IN ('queued','running','waiting')
		AND (deadline <= clock_timestamp() OR NOT (`+liveWait+`) OR (lease_until <= clock_timestamp()
		  AND (operation_id IS NOT NULL OR attempt_id IS NOT NULL OR retries>=2)))
		FOR UPDATE SKIP LOCKED)
		UPDATE ai_jobs j SET worker_id=NULL,lease_until=NULL,waiting_since=NULL,consent_wake=NULL,status=CASE
			WHEN operation_id IS NOT NULL OR attempt_id IS NOT NULL THEN 'uncertain'
			WHEN status='waiting' OR deadline<=clock_timestamp() THEN 'expired' ELSE 'failed' END
		FROM ended WHERE j.id=ended.id`)
	return err
}

func queueRoom(ctx context.Context, tx pgx.Tx) error {
	var full bool
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER(WHERE status='queued')>=20
		OR count(*)>=20+(SELECT sum(capacity) FROM ai_pool_slots)
		FROM ai_jobs WHERE status IN ('queued','running','waiting')`).Scan(&full)
	if err != nil {
		return err
	}
	if full {
		return contract.ErrQueueFull
	}
	return nil
}

// Scope.Groups is excluded from JSON at public boundaries. Preserve it only
// inside the encrypted job and its scope-specific trigger fingerprint.
type storedJob struct {
	contract.Job
	Groups []string
}

func jobBinding(owner, id string) RecordBinding {
	return RecordBinding{owner, id, "ai_jobs", 1}
}

func validJobText(v string) bool {
	return len(v) > 0 && len(v) <= 1024 && utf8.ValidString(v) && strings.TrimSpace(v) == v && !strings.ContainsRune(v, 0)
}

// Enqueue is idempotent for an identical job ID and immutable input. Distinct
// event IDs can additionally coalesce via a monitor-supplied incident key.
func (s *AIStore) Enqueue(ctx context.Context, j contract.Job) (string, error) {
	return s.enqueueJob(ctx, j, nil)
}

// Partial selections must not fall through to a legacy job or authority.
func hasReadSelection(q contract.Scope) bool {
	return q.AccessID != "" || q.AccessRev != 0 || q.ReadPrincipal != ""
}

func (s *AIStore) checkModelJob(ctx context.Context, tx pgx.Tx, j contract.Job) error {
	q := j.Scope
	if !hasReadSelection(q) {
		return nil
	}
	if j.Pool != "interactive" || j.InputRef != q.InvestigationID {
		return contract.ErrDispatchDenied
	}
	_, err := s.checkModelAccess(ctx, tx, q)
	return err
}

func (s *AIStore) enqueueJob(ctx context.Context, j contract.Job, admit *threadAdmission) (string, error) {
	if !validBudgetID(j.ID) || j.Status != "" || !validJobText(j.InputRef) ||
		(j.Pool != "interactive" && j.Pool != "background") || j.Deadline.After(j.Scope.ExpiresAt) ||
		(j.DedupKey != "" && (j.Pool != "background" || !validJobText(j.DedupKey))) {
		return "", contract.ErrInvalidJob
	}
	data, err := json.Marshal(storedJob{j, j.Scope.Groups})
	if err != nil || len(data) > 64<<10 {
		return "", contract.ErrInvalidJob
	}
	var digest []byte
	if j.DedupKey != "" {
		key, err := json.Marshal(storedJob{contract.Job{Scope: j.Scope, DedupKey: j.DedupKey}, j.Scope.Groups})
		if err != nil {
			return "", contract.ErrInvalidJob
		}
		sum := sha256.Sum256(key)
		digest = sum[:]
	}
	id := j.ID
	fp := sha256.Sum256(data)
	err = s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		var stopKey []byte
		if j.Pool == "interactive" && j.Scope.InvestigationID != "" {
			stopKey = consentKey(j.Scope)
			if err := lockConsentScope(ctx, tx, stopKey); err != nil {
				return err
			}
		}
		if err := lockAdmission(ctx, tx); err != nil {
			return err
		}
		var now time.Time
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return err
		}
		if !contract.ValidBudgetScope(j.Scope, now) || !j.Deadline.Truncate(time.Microsecond).After(now) || j.Deadline.After(now.Add(24*time.Hour)) {
			return contract.ErrInvalidJob
		}
		// The writer lock also serializes SetDefaultModel. A picker change
		// during a metadata handshake must not launch the old destination.
		if admit != nil && admit.defaultRevision != 0 {
			d, err := readDefault(ctx, tx, j.Scope.ActorID, j.Scope.BindingID)
			if err != nil {
				return err
			}
			if d.Revision != admit.defaultRevision || d.AccessID != j.Scope.AccessID || d.AccessRev != j.Scope.AccessRev {
				return contract.ErrConflict
			}
		}
		if err := s.checkModelJob(ctx, tx, j); err != nil {
			return err
		}
		if err := expireJobs(ctx, tx); err != nil {
			return err
		}
		var prev []byte
		err = tx.QueryRow(ctx, "SELECT job_id::text,fingerprint FROM ai_job_requests WHERE request_id=$1", j.ID).Scan(&id, &prev)
		resume := admit != nil && admit.previous == j.ID
		switch {
		case err == nil:
			if !bytes.Equal(prev, fp[:]) {
				return contract.ErrConflict
			}
			if admit == nil {
				return nil
			}
			// Only a follow-up may reuse an ID, and only for its original input.
			if !resume || id != j.ID {
				return contract.ErrConflict
			}
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		case resume:
			return contract.ErrConflict
		}
		// Honor retries of the original request above, but never admit new
		// work that the durable Stop prevents from receiving consent.
		if stopKey != nil {
			var stopped bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM ai_consent_stops WHERE stop_key=$1)", stopKey).Scan(&stopped); err != nil {
				return err
			}
			if stopped {
				return contract.ErrDispatchDenied
			}
		}
		if resume {
			if err := resumeJob(ctx, tx, j.ID, admit.epoch); err != nil {
				return err
			}
			if admit.snapshot != nil {
				return saveThreadTx(ctx, tx, ring, *admit.snapshot)
			}
			return nil
		}
		if admit != nil && admit.previous != "" {
			if err := s.waitingThread(ctx, tx, j, *admit); err != nil {
				return err
			}
		}
		remember := func() error {
			_, err := tx.Exec(ctx, `INSERT INTO ai_job_requests(request_id,job_id,fingerprint) VALUES($1,$2,$3)`, j.ID, id, fp[:])
			return err
		}
		if digest != nil {
			// The expiry sweep skips locked rows. Never wait under the admission
			// lock or record a trigger against work that is no longer viable.
			err = tx.QueryRow(ctx, `SELECT id::text FROM ai_jobs WHERE dedup_hash=$1
				AND status IN ('queued','running','waiting') FOR UPDATE NOWAIT`, digest).Scan(&id)
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
				return contract.ErrConflict
			}
			if err == nil {
				var eligible, full bool
				if err := tx.QueryRow(ctx, `SELECT deadline>clock_timestamp() AND
					(status<>'running' OR lease_until>clock_timestamp() OR
					 (attempt_id IS NULL AND operation_id IS NULL AND retries<2)),
					(SELECT count(*)>=256 FROM ai_job_requests WHERE job_id=$1)
					FROM ai_jobs WHERE id=$1`, id).Scan(&eligible, &full); err != nil {
					return err
				}
				if !eligible {
					return contract.ErrConflict
				}
				if full {
					return contract.ErrQueueFull
				}
				return remember()
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if err := queueRoom(ctx, tx); err != nil {
			return err
		}
		c, version, err := ring.seal(jobBinding(j.Scope.ActorID, j.ID), data)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,dedup_hash,ciphertext,key_version)
			VALUES ($1,$2,$3,'queued',$4,$5,$6,$7)`, id, j.Scope.ActorID, j.Pool, j.Deadline, digest, c, version)
		if err != nil {
			return err
		}
		if err := remember(); err != nil {
			return err
		}
		if admit != nil && admit.snapshot != nil {
			return saveThreadTx(ctx, tx, ring, *admit.snapshot)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func (s *AIStore) Claim(ctx context.Context, workerID, pool string) (contract.Lease, error) {
	return s.ClaimScheduled(ctx, workerID, pool, func() bool { return true })
}

// ClaimScheduled evaluates pressure after waiting for the admission lock.
// The predicate must only consult in-memory state and must not perform I/O.
func (s *AIStore) ClaimScheduled(ctx context.Context, workerID, pool string, allowBackground func() bool) (contract.Lease, error) {
	var l contract.Lease
	var claimErr error
	if !validJobText(workerID) || allowBackground == nil {
		return l, contract.ErrInvalidJob
	}
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		// An empty snapshot needs neither admission nor expiry. Include
		// every pool and state handled by expireJobs (ai_jobs_expiry).
		// A later enqueue is visible next poll. For a nonempty queue the
		// lock and the fresh snapshots after it are still mandatory.
		lock, err := tx.Exec(ctx, queueLockSQL+` WHERE EXISTS (
			SELECT FROM ai_jobs WHERE status IN ('queued','running','waiting'))`)
		if err != nil || lock.RowsAffected() == 0 {
			return err
		}
		if err := expireJobs(ctx, tx); err != nil {
			return err
		}
		var room bool
		err = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM ai_jobs WHERE status='running'
			AND ($1='shared' OR pool=$1) AND lease_until>clock_timestamp()) < capacity
			FROM ai_pool_slots WHERE pool=$1 AND EXISTS(SELECT FROM ai_pause WHERE singleton AND NOT paused)`, pool).Scan(&room)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || !room {
			return err
		}
		interactiveOnly := pool == "interactive" || !allowBackground()
		if pool == "background" && interactiveOnly {
			return nil
		}
		// Consume a fresh approval directly under the normal slot limit.
		// A wake does not manufacture a 21st queued job, and another pause
		// cannot consume the same wake again.
		var owner, jobPool string
		var deadline time.Time
		var ciphertext []byte
		var version int
		err = tx.QueryRow(ctx, `WITH next AS (
			SELECT id FROM ai_jobs WHERE ($1='shared' OR pool=$1) AND (NOT $2 OR pool='interactive')
			AND deadline>clock_timestamp() AND (status='queued' OR
				(status='waiting' AND pool='interactive' AND EXISTS(
					SELECT FROM ai_consents c WHERE c.id=ai_jobs.consent_wake AND c.job_id=ai_jobs.id
					AND c.expires_at>clock_timestamp()
					AND NOT EXISTS(SELECT FROM ai_consent_stops WHERE stop_key=c.stop_key))) OR
				(status='running' AND lease_until<=clock_timestamp() AND retries<2
				 AND attempt_id IS NULL AND operation_id IS NULL))
			ORDER BY (pool='interactive') DESC,created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED)
			UPDATE ai_jobs j SET status='running',worker_id=$3,epoch=epoch+1,consent_wake=NULL,waiting_since=NULL,
				retries=retries+(status='running')::int,
				lease_until=least(deadline,clock_timestamp()+$4::interval)
			FROM next WHERE j.id=next.id AND deadline>clock_timestamp() AND (`+liveWait+`)
			RETURNING j.id::text,worker_id,epoch,lease_until,j.owner_id,j.pool,j.deadline,j.ciphertext,j.key_version`,
			pool, interactiveOnly, workerID, contract.LeaseDuration).
			Scan(&l.JobID, &l.WorkerID, &l.Epoch, &l.ExpiresAt, &owner, &jobPool, &deadline, &ciphertext, &version)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Use one keyring snapshot. An unavailable mount or missing key
		// version is an operational error and must not consume a claim.
		ring, err := s.keyring()
		if err != nil || ring.Keys[version] == "" {
			return errAIRing
		}
		raw, err := Decrypt(ciphertext, ring.Keys[version])
		if err != nil {
			// The material for this version might temporarily be wrong.
			// Return no grant, but retain the lease and bounded expiry
			// retries so a corrupt ciphertext cannot block the queue forever.
			claimErr = errAIRecord
			return nil
		}
		payload, err := unpackAIRecord(jobBinding(owner, l.JobID), raw, version)
		clear(raw)
		if err == nil {
			var j contract.Job
			j, err = validateJobPayload(owner, l.JobID, jobPool, deadline, payload)
			clear(payload)
			if err == nil {
				err = s.checkModelJob(ctx, tx, j)
			}
		}
		if err == nil {
			// Key retrieval and live policy checks may outlast this lease.
			return lockLease(ctx, tx, l)
		}
		if !errors.Is(err, errAIRecord) && !errors.Is(err, contract.ErrDispatchDenied) {
			return err
		}
		// An authenticated but invalid job or a revoked selection is
		// terminal. A rollback would keep selecting the same bad job.
		claimErr = err
		_, err = tx.Exec(ctx, `UPDATE ai_jobs SET status='failed',worker_id=NULL,lease_until=NULL
			WHERE id=$1`, l.JobID)
		return err
	})
	if err != nil {
		return contract.Lease{}, err
	}
	if claimErr != nil {
		return contract.Lease{}, claimErr
	}
	if l.JobID == "" {
		return l, contract.ErrNoJob
	}
	l.ExpiresAt = l.ExpiresAt.UTC()
	return l, nil
}
