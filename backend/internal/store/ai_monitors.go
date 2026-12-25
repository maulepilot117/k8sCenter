package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func RollbackAIMonitorsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 57, "migrations/000057_ai_monitors.down.sql")
}

// Pin.Groups is omitted from wire JSON, but is part of the private delegation.
type storedMonitor struct {
	contract.Monitor
	Groups []string
}

func (s *AIStore) PutMonitor(ctx context.Context, m contract.Monitor) error {
	if !validBudgetID(m.ID) || !validJobText(m.OwnerID) || !validJobText(m.ClusterID) ||
		!validJobText(m.Config.IdentityID) || m.Revision < 1 {
		return contract.ErrInvalidJob
	}
	delegation := sha256.Sum256([]byte(m.Config.IdentityID))
	data, err := json.Marshal(storedMonitor{m, m.Pin.Groups})
	if err != nil || len(data) > 64<<10 {
		return contract.ErrInvalidJob
	}
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		// The rotation lock also serializes the per-cluster definition limit.
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		c, v, err := ring.seal(RecordBinding{m.OwnerID, m.ID, "ai_monitors", m.Revision}, data)
		if err != nil {
			return err
		}
		args := []any{m.ID, m.OwnerID, m.ClusterID, m.State, m.Revision, c, v, delegation[:]}
		query := `UPDATE ai_monitors SET owner_id=$2,state=$4,revision=$5,ciphertext=$6,key_version=$7,delegation_hash=$8
			WHERE id=$1 AND cluster_id=$3 AND revision=$5-1`
		if m.Revision == 1 {
			query = `INSERT INTO ai_monitors(id,owner_id,cluster_id,state,revision,ciphertext,key_version,delegation_hash)
				SELECT $1,$2,$3,$4,$5,$6,$7,$8 WHERE (SELECT count(*) FROM ai_monitors WHERE cluster_id=$3)<256
				ON CONFLICT DO NOTHING`
		} else {
			if err := lockQueue(ctx, tx); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, query, args...)
		if isPgError(err, "23505") {
			return contract.ErrConflict
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		if err := recordSchedule(ctx, tx, m); err != nil {
			return err
		}
		// Old approvals and pending runs cannot cross a policy edit, disable,
		// suspension or change of owner. Live workers fence dispatch separately.
		if m.Revision > 1 {
			_, err = tx.Exec(ctx, `UPDATE ai_jobs j SET status='canceled' FROM ai_monitor_runs r
				WHERE j.id=r.job_id AND r.monitor_id=$1 AND j.status IN ('waiting','queued')`, m.ID)
		}
		return err
	})
}

func (s *AIStore) Monitor(ctx context.Context, id string) (contract.Monitor, error) {
	var m contract.Monitor
	if !validBudgetID(id) {
		return m, contract.ErrNoJob
	}
	var owner, cluster, state string
	var revision int64
	var delegation, c []byte
	var v int
	err := s.db.Pool.QueryRow(ctx, `SELECT owner_id,cluster_id,state,revision,ciphertext,key_version,delegation_hash
		FROM ai_monitors WHERE id=$1`, id).Scan(&owner, &cluster, &state, &revision, &c, &v, &delegation)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, contract.ErrNoJob
	}
	if err != nil {
		return m, err
	}
	data, err := s.Open(RecordBinding{owner, id, "ai_monitors", revision}, c, v)
	if err != nil {
		return m, err
	}
	var saved storedMonitor
	if json.Unmarshal(data, &saved) != nil || saved.ID != id || saved.OwnerID != owner ||
		saved.ClusterID != cluster || saved.State != state || saved.Revision != revision {
		return m, errAIRecord
	}
	expected := sha256.Sum256([]byte(saved.Config.IdentityID))
	if !bytes.Equal(expected[:], delegation) {
		return m, errAIRecord
	}
	saved.Pin.Groups = saved.Groups
	return saved.Monitor, nil
}

func (s *AIStore) MonitorIDs(ctx context.Context, cluster, owner string) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT id::text FROM ai_monitors
		WHERE cluster_id=$1 AND ($2='' OR owner_id=$2) ORDER BY id LIMIT 256`, cluster, owner)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// runContent holds only data absent from the authenticated queue input.
type runContent struct {
	EventID, Source string
	ObservedAt      time.Time
	Prompt, Finding string
	Collection      *contract.CollectionResult `json:",omitempty"`
}

func sealRun(ring aiKeyring, b RecordBinding, content runContent) ([]byte, int, error) {
	data, err := json.Marshal(content)
	if err != nil || len(data) > 64<<10 {
		return nil, 0, contract.ErrInvalidJob
	}
	return ring.seal(b, data)
}

// AdmitMonitor serializes the event receipt, cooldown and background slot
// with ordinary job admissions. A quota or queue refusal spends no receipt.
func (s *AIStore) AdmitMonitor(ctx context.Context, r contract.MonitorRun, cooldownSeconds int) (string, error) {
	if !validBudgetID(r.JobID) || !validBudgetID(r.MonitorID) || !validJobText(r.EventID) || !validJobText(r.Source) ||
		r.ObservedAt.IsZero() || r.Revision < 1 || r.Approved || r.Finding != "" || r.Status != "" ||
		cooldownSeconds < 0 || cooldownSeconds > 86400 || len(r.Prompt) > 64<<10 || !utf8.ValidString(r.Prompt) {
		return "", contract.ErrInvalidJob
	}
	digest := sha256.Sum256([]byte(r.Source + "\x00" + r.EventID))
	id := ""
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		if err := lockAdmission(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `SELECT FROM ai_monitors WHERE id=$1 AND revision=$2 AND state='active'
			AND owner_id=$3 AND cluster_id=$4 FOR UPDATE`, r.MonitorID, r.Revision, r.Scope.ActorID, r.Scope.ClusterID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		err = tx.QueryRow(ctx, `SELECT coalesce(r.job_id::text,'') FROM ai_monitor_events e
			LEFT JOIN ai_monitor_runs r ON e.job_id=r.job_id AND r.revision=$3
			WHERE e.monitor_id=$1 AND e.event_hash=$2`, r.MonitorID, digest[:], r.Revision).Scan(&id)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var now time.Time
		var cooling bool
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp(),EXISTS(SELECT FROM ai_monitor_events WHERE monitor_id=$1
			AND job_id IS NOT NULL AND created_at>statement_timestamp()-$2*interval '1 second')`,
			r.MonitorID, cooldownSeconds).Scan(&now, &cooling); err != nil {
			return err
		}
		if !contract.ValidBudgetScope(r.Scope, now) || !r.ExpiresAt.Truncate(time.Microsecond).After(now) ||
			r.ExpiresAt.After(r.Scope.ExpiresAt) || r.ExpiresAt.After(now.Add(24*time.Hour)) {
			return contract.ErrInvalidJob
		}
		if cooling {
			_, err = tx.Exec(ctx, "INSERT INTO ai_monitor_events(monitor_id,event_hash) VALUES($1,$2)", r.MonitorID, digest[:])
			return err
		}
		if err := expireJobs(ctx, tx); err != nil {
			return err
		}
		if err := queueRoom(ctx, tx); err != nil {
			return err
		}
		j := contract.Job{ID: r.JobID, Pool: "background", Deadline: r.ExpiresAt, Scope: r.Scope, InputRef: "monitor:" + r.MonitorID}
		data, err := json.Marshal(storedJob{j, j.Scope.Groups})
		if err != nil || len(data) > 64<<10 {
			return contract.ErrInvalidJob
		}
		c, v, err := ring.seal(jobBinding(j.Scope.ActorID, j.ID), data)
		if err != nil {
			return err
		}
		status := "queued"
		if r.Held {
			status = "waiting"
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ai_jobs(id,owner_id,pool,status,deadline,ciphertext,key_version)
			VALUES($1,$2,'background',$3,$4,$5,$6)`, j.ID, j.Scope.ActorID, status, j.Deadline, c, v); err != nil {
			return err
		}
		fp := sha256.Sum256(data)
		if _, err := tx.Exec(ctx, "INSERT INTO ai_job_requests(request_id,job_id,fingerprint) VALUES($1,$1,$2)", j.ID, fp[:]); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO ai_monitor_events(monitor_id,event_hash,job_id) VALUES($1,$2,$3)",
			r.MonitorID, digest[:], j.ID); err != nil {
			return err
		}
		c, v, err = sealRun(ring, RecordBinding{j.Scope.ActorID, j.ID, "ai_monitor_runs", r.Revision},
			runContent{EventID: r.EventID, Source: r.Source, ObservedAt: r.ObservedAt, Prompt: r.Prompt, Collection: r.Collection})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO ai_monitor_runs(job_id,monitor_id,revision,held,ciphertext,key_version)
			VALUES($1,$2,$3,$4,$5,$6)`, j.ID, r.MonitorID, r.Revision, r.Held, c, v)
		id = j.ID
		return err
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

func (s *AIStore) ReviewMonitor(ctx context.Context, id, job string, rev int64) error {
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockQueue(ctx, tx); err != nil {
			return err
		}
		if err := expireJobs(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, "SELECT FROM ai_monitors WHERE id=$1 AND revision=$2 AND state='active' FOR UPDATE", id, rev)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		tag, err = tx.Exec(ctx, `UPDATE ai_monitor_runs SET approved=true WHERE monitor_id=$1 AND job_id=$2
			AND revision=$3 AND held AND NOT approved AND ciphertext IS NOT NULL`, id, job, rev)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		// A held run has never been claimed, so only review can resume epoch zero.
		return resumeJob(ctx, tx, job, 0)
	})
}

func (s *AIStore) MonitorRunIDs(ctx context.Context, id string, rev int64) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT job_id::text FROM ai_monitor_runs
		WHERE monitor_id=$1 AND revision=$2 AND ciphertext IS NOT NULL
		AND created_at>statement_timestamp()-interval '720 hours'
		ORDER BY created_at DESC,job_id LIMIT 20`, id, rev)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *AIStore) MonitorRun(ctx context.Context, job string) (contract.MonitorRun, error) {
	var r contract.MonitorRun
	var owner string
	var cipher, jobCipher []byte
	var version, jobVersion int
	err := s.db.Pool.QueryRow(ctx, `SELECT r.monitor_id::text,r.revision,r.held,r.approved,
		CASE WHEN j.status IN ('waiting','queued') AND j.deadline<=statement_timestamp() THEN 'expired' ELSE j.status END,
		j.deadline,j.owner_id,
		CASE WHEN r.created_at>statement_timestamp()-interval '720 hours' THEN r.ciphertext END,
		coalesce(r.key_version,0),j.ciphertext,coalesce(j.key_version,0)
		FROM ai_monitor_runs r JOIN ai_jobs j ON j.id=r.job_id WHERE r.job_id=$1`, job).
		Scan(&r.MonitorID, &r.Revision, &r.Held, &r.Approved, &r.Status, &r.ExpiresAt, &owner, &cipher, &version, &jobCipher, &jobVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.MonitorRun{}, contract.ErrNoJob
	}
	if err != nil {
		return contract.MonitorRun{}, err
	}
	if cipher == nil || jobCipher == nil {
		return contract.MonitorRun{}, contract.ErrInvalidJob
	}
	j, err := s.decodeJob(owner, job, "background", r.ExpiresAt, jobCipher, jobVersion)
	if err != nil {
		return contract.MonitorRun{}, err
	}
	if j.InputRef != "monitor:"+r.MonitorID {
		return contract.MonitorRun{}, errAIRecord
	}
	data, err := s.Open(RecordBinding{owner, job, "ai_monitor_runs", r.Revision}, cipher, version)
	if err != nil {
		return contract.MonitorRun{}, err
	}
	var content runContent
	if json.Unmarshal(data, &content) != nil {
		return contract.MonitorRun{}, errAIRecord
	}
	r.JobID, r.Scope, r.ExpiresAt = job, j.Scope, j.Deadline
	r.EventID, r.Source, r.ObservedAt = content.EventID, content.Source, content.ObservedAt
	r.Prompt, r.Finding = content.Prompt, content.Finding
	r.Collection = content.Collection
	return r, nil
}

// BeginMonitorDispatch admits one handler per lease epoch. Duplicate worker
// requests must not run even the error-finalization path of the winner.
func (s *AIStore) BeginMonitorDispatch(ctx context.Context, l contract.Lease) error {
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE ai_monitor_runs SET dispatch_epoch=$3
			WHERE job_id=$1 AND dispatch_epoch<$3
			AND EXISTS (SELECT FROM ai_jobs WHERE `+liveJob+` AND attempt_id IS NULL)`, l.JobID, l.WorkerID, l.Epoch)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrLeaseLost
		}
		return nil
	})
}

// CompleteMonitor publishes a finding and releases its lease atomically.
// A stale definition or refused save must never leave a successful provider
// transfer eligible for another worker. Roll back only the rejected publication,
// fail the job under the live lease, then return the original error.
func (s *AIStore) CompleteMonitor(ctx context.Context, l contract.Lease, status, finding string) error {
	switch status {
	case "completed":
	case "failed", "uncertain":
		if finding != "" {
			return contract.ErrInvalidJob
		}
	default:
		return contract.ErrInvalidJob
	}
	var refused error
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		var ring aiKeyring
		if status == "completed" {
			var err error
			ring, err = s.lockGrantKeys(ctx, tx)
			if err != nil {
				return err
			}
		}
		if err := lockLease(ctx, tx, l); err != nil {
			return err
		}
		if status == "completed" {
			err := pgx.BeginFunc(ctx, tx, func(save pgx.Tx) error {
				return publishMonitorFinding(ctx, save, ring, l.JobID, finding)
			})
			if err != nil {
				if !IsAIContentQuota(err) && !errors.Is(err, contract.ErrConflict) && !errors.Is(err, contract.ErrInvalidJob) {
					return err
				}
				refused, status = err, "failed"
			}
		}
		// Quota updates may wait for other writers. Fence after the wait.
		tag, err := tx.Exec(ctx, `UPDATE ai_jobs SET status=$4,worker_id=NULL,lease_until=NULL WHERE `+liveJob+`
			AND (attempt_id IS NULL OR ($4='uncertain' AND EXISTS (
				SELECT FROM ai_dispatches d WHERE d.attempt_id=ai_jobs.attempt_id
				AND d.epoch=$3 AND d.outcome='uncertain')))
			AND EXISTS (SELECT FROM ai_monitor_runs WHERE job_id=$1)`, l.JobID, l.WorkerID, l.Epoch, status)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrLeaseLost
		}
		return nil
	})
	if err != nil {
		return err
	}
	return refused
}

func publishMonitorFinding(ctx context.Context, tx pgx.Tx, ring aiKeyring, job, finding string) error {
	if len(finding) > 32<<10 || !utf8.ValidString(finding) {
		return contract.ErrInvalidJob
	}
	var owner string
	var revision int64
	var c []byte
	var version int
	err := tx.QueryRow(ctx, `SELECT j.owner_id,r.revision,r.ciphertext,r.key_version
		FROM ai_monitor_runs r JOIN ai_jobs j ON j.id=r.job_id JOIN ai_monitors m ON m.id=r.monitor_id
		WHERE j.id=$1 AND r.revision=m.revision AND m.state='active' AND (NOT r.held OR r.approved)
		FOR UPDATE OF m,r`, job).Scan(&owner, &revision, &c, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.ErrConflict
	}
	if err != nil {
		return err
	}
	b := RecordBinding{owner, job, "ai_monitor_runs", revision}
	data, err := openMonitorRecord(ring, b, c, version)
	if err != nil {
		return err
	}
	defer clear(data)
	var content runContent
	if json.Unmarshal(data, &content) != nil {
		return errAIRecord
	}
	content.Finding = finding
	c, version, err = sealRun(ring, b, content)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE ai_monitor_runs SET ciphertext=$2,key_version=$3 WHERE job_id=$1", job, c, version)
	return err
}

func openMonitorRecord(ring aiKeyring, b RecordBinding, c []byte, version int) ([]byte, error) {
	raw, err := Decrypt(c, ring.Keys[version])
	if err != nil {
		return nil, errAIRecord
	}
	defer clear(raw)
	return unpackAIRecord(b, raw, version)
}

func (s *AIStore) PurgeMonitors(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := s.db.Pool.Exec(ctx, `DELETE FROM ai_monitor_events WHERE (monitor_id,event_hash) IN (
		SELECT monitor_id,event_hash FROM ai_monitor_events WHERE job_id IS NULL
		AND created_at<=statement_timestamp()-interval '720 hours'
		ORDER BY created_at LIMIT 500 FOR UPDATE SKIP LOCKED)`); err != nil {
		return err
	}
	_, err := s.db.Pool.Exec(ctx, `UPDATE ai_monitor_runs SET ciphertext=NULL,key_version=NULL WHERE job_id IN (
		SELECT job_id FROM ai_monitor_runs WHERE ciphertext IS NOT NULL
		AND created_at<=statement_timestamp()-interval '720 hours'
		ORDER BY created_at,job_id LIMIT 100 FOR UPDATE SKIP LOCKED)`)
	return err
}

func rewrapMonitors(ctx context.Context, tx pgx.Tx, ring aiKeyring, limit int) (int, error) {
	type entry struct {
		Owner, ID  string
		Revision   int64
		Version    int
		Ciphertext []byte
	}
	count := 0
	for _, table := range []struct{ purpose, query, update string }{
		{"ai_monitors", `SELECT owner_id,id::text,revision,key_version,ciphertext FROM ai_monitors
			WHERE key_version<$1 ORDER BY key_version,id LIMIT $2 FOR UPDATE`,
			"UPDATE ai_monitors SET ciphertext=$2,key_version=$3 WHERE id=$1"},
		{"ai_monitor_runs", `SELECT j.owner_id,r.job_id::text,r.revision,r.key_version,r.ciphertext
			FROM ai_monitor_runs r JOIN ai_jobs j ON j.id=r.job_id WHERE r.key_version<$1
			ORDER BY r.key_version,r.job_id LIMIT $2 FOR UPDATE OF r`,
			"UPDATE ai_monitor_runs SET ciphertext=$2,key_version=$3 WHERE job_id=$1"},
		{"ai_simulations", `SELECT owner_id,id::text,revision,key_version,ciphertext FROM ai_simulations
			WHERE key_version<$1 ORDER BY key_version,id LIMIT $2 FOR UPDATE`,
			"UPDATE ai_simulations SET ciphertext=$2,key_version=$3 WHERE id=$1"},
	} {
		if count == limit {
			break
		}
		rows, err := tx.Query(ctx, table.query, ring.Active, limit-count)
		if err != nil {
			return 0, err
		}
		batch, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entry])
		if err != nil {
			return 0, err
		}
		for _, row := range batch {
			b := RecordBinding{row.Owner, row.ID, table.purpose, row.Revision}
			data, err := openMonitorRecord(ring, b, row.Ciphertext, row.Version)
			if err != nil {
				return 0, err
			}
			c, v, err := ring.seal(b, data)
			clear(data)
			if err != nil {
				return 0, err
			}
			if _, err := tx.Exec(ctx, table.update, row.ID, c, v); err != nil {
				return 0, err
			}
			count++
		}
	}
	return count, nil
}
