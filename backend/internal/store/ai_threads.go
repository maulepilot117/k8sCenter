package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Bound both retained data and the work of reauthorizing every search result.
const maxPrivateThreads = 100

// Preserve the existing admission error for internal queue callers.
var ErrPrivateThreadLimit = errors.Join(contract.ErrQueueFull, errors.New("private thread limit reached"))

func threadBinding(t contract.Thread) RecordBinding {
	// Canonical UUID followed by expiry and then the arbitrary cluster name.
	row := t.ID + "/" + t.ExpiresAt.UTC().Format(time.RFC3339Nano) + "/" + t.ClusterID
	return RecordBinding{t.OwnerID, row, "ai_threads", t.Revision}
}

// SaveThread is insert-only at revision zero. An update can never resurrect
// deleted history. Backend actions use a zero lease. Worker actions must
// match the encrypted job scope and the current transfer, including absence.
func (s *AIStore) SaveThread(ctx context.Context, t contract.Thread, l contract.Lease, attempt string) error {
	worker := l != (contract.Lease{})
	if worker && t.Revision == 0 || attempt != "" && (!worker || !validBudgetID(attempt)) {
		return contract.ErrLeaseLost
	}
	refused := false
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		// Serializes creation counts across replicas and fences stale keys.
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		if worker {
			if err := lockLease(ctx, tx, l); err != nil {
				return err
			}
			j, err := s.readJob(ctx, tx, l)
			if err != nil {
				return err
			}
			if j.Scope.ActorID != t.OwnerID || j.Scope.ClusterID != t.ClusterID || j.Scope.InvestigationID != t.ID {
				return contract.ErrLeaseLost
			}
			if err := s.checkModelJob(ctx, tx, j); err != nil {
				return err
			}
		}
		if !worker || attempt != "" {
			err = saveThreadTx(ctx, tx, ring, t)
		} else {
			// A trigger refusal aborts the statement. Roll it back to a
			// savepoint, retaining the outer job lock and ownership checks.
			err = pgx.BeginFunc(ctx, tx, func(inner pgx.Tx) error { return saveThreadTx(ctx, inner, ring, t) })
			if IsAIContentQuota(err) {
				tag, err := tx.Exec(ctx, `UPDATE ai_threads SET quota_refused=true
					WHERE id=$1 AND owner_id=$2 AND cluster_id=$3 AND revision=$4 AND expires_at>clock_timestamp()`, t.ID, t.OwnerID, t.ClusterID, t.Revision)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return contract.ErrConflict
				}
				// Never change an in-flight reservation or enable a replay.
				tag, err = tx.Exec(ctx, `UPDATE ai_jobs SET status='failed',worker_id=NULL,lease_until=NULL
					WHERE `+liveJob+` AND attempt_id IS NULL AND operation_id IS NULL`, l.JobID, l.WorkerID, l.Epoch)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return contract.ErrLeaseLost
				}
				refused = true
				return nil
			}
		}
		if err != nil {
			return err
		}
		if worker {
			// Recheck after all lock waits and encryption. Failure rolls
			// back the update while the transaction still owns both rows.
			tag, err := tx.Exec(ctx, `SELECT 1 FROM ai_jobs WHERE `+liveJob+`
                AND coalesce(attempt_id::text,'')=$4 AND operation_id IS NULL`, l.JobID, l.WorkerID, l.Epoch, attempt)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return contract.ErrLeaseLost
			}
		}
		return nil
	})
	if err == nil && refused {
		return contract.ErrThreadQuota
	}
	return err
}

// saveThreadTx requires the keyring lock before any job or snapshot locks.
func saveThreadTx(ctx context.Context, tx pgx.Tx, ring aiKeyring, t contract.Thread) error {
	if !validBudgetID(t.ID) || !validJobText(t.OwnerID) || !validJobText(t.ClusterID) ||
		t.Revision < 0 || t.Revision == math.MaxInt64 || len(t.Data) > 1<<20 || !json.Valid(t.Data) {
		return contract.ErrInvalidJob
	}
	if t.Revision == 0 {
		var full bool
		if err := tx.QueryRow(ctx, `SELECT count(*)>=$2,clock_timestamp()+interval '720 hours'
                FROM ai_threads WHERE owner_id=$1 AND expires_at>statement_timestamp()`, t.OwnerID, maxPrivateThreads).Scan(&full, &t.ExpiresAt); err != nil {
			return err
		}
		if full {
			return ErrPrivateThreadLimit
		}
	} else {
		err := tx.QueryRow(ctx, `SELECT expires_at FROM ai_threads WHERE id=$1 AND owner_id=$2 AND cluster_id=$3
                AND revision=$4 AND NOT quota_refused AND expires_at>clock_timestamp() FOR UPDATE`, t.ID, t.OwnerID, t.ClusterID, t.Revision).Scan(&t.ExpiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConflict
		}
		if err != nil {
			return err
		}
	}
	t.Revision++
	c, v, err := ring.seal(threadBinding(t), t.Data)
	if err != nil {
		return err
	}
	if t.Revision == 1 {
		tag, err := tx.Exec(ctx, `INSERT INTO ai_threads(id,owner_id,cluster_id,revision,created_at,expires_at,ciphertext,key_version)
                VALUES($1,$2,$3,1,$4::timestamptz-interval '720 hours',$4,$5,$6) ON CONFLICT DO NOTHING`,
			t.ID, t.OwnerID, t.ClusterID, t.ExpiresAt, c, v)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE ai_threads SET revision=revision+1,ciphertext=$2,key_version=$3
            WHERE id=$1 AND expires_at>clock_timestamp()`, t.ID, c, v)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return nil
}

func (s *AIStore) LoadThread(ctx context.Context, owner, cluster, id string) (contract.Thread, error) {
	if !validBudgetID(id) {
		return contract.Thread{}, contract.ErrNoJob
	}
	t := contract.Thread{ID: id, OwnerID: owner, ClusterID: cluster}
	var c []byte
	var v int
	err := s.db.Pool.QueryRow(ctx, `SELECT revision,expires_at,ciphertext,key_version,quota_refused FROM ai_threads
        WHERE id=$1 AND owner_id=$2 AND cluster_id=$3 AND expires_at>clock_timestamp()`, id, owner, cluster).Scan(&t.Revision, &t.ExpiresAt, &c, &v, &t.QuotaRefused)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.Thread{}, contract.ErrNoJob
	}
	if err != nil {
		return contract.Thread{}, err
	}
	t.ExpiresAt = t.ExpiresAt.UTC()
	t.Data, err = s.Open(threadBinding(t), c, v)
	if err != nil {
		return contract.Thread{}, err
	}
	return t, nil
}

// ListThreadIDs returns internal candidates only. Load and reauthorize all
// contributing sources before exposing even the existence of each result.
func (s *AIStore) ListThreadIDs(ctx context.Context, owner, cluster string) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT id::text FROM ai_threads WHERE owner_id=$1 AND cluster_id=$2
        AND expires_at>statement_timestamp() ORDER BY created_at DESC,id LIMIT $3`, owner, cluster, maxPrivateThreads)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *AIStore) DeleteThread(ctx context.Context, owner, cluster, id string, rev int64) error {
	if !validBudgetID(id) || rev < 1 {
		return contract.ErrConflict
	}
	tag, err := s.db.Pool.Exec(ctx, `DELETE FROM ai_threads WHERE id=$1 AND owner_id=$2 AND cluster_id=$3
        AND revision=$4 AND expires_at>clock_timestamp()`, id, owner, cluster, rev)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return nil
}

func (s *AIStore) PurgeThreads(ctx context.Context) error {
	_, err := s.db.Pool.Exec(ctx, `DELETE FROM ai_threads WHERE id IN (
        SELECT id FROM ai_threads WHERE expires_at<=statement_timestamp()
        ORDER BY expires_at LIMIT 500 FOR UPDATE SKIP LOCKED)`)
	return err
}

// InvestigationModel selects the exact current capability report, independent
// of the settings page's list limit. Never fetch the credential itself.
func (s *AIStore) InvestigationModel(ctx context.Context, route string, rev int64, model string) (contract.ModelSnapshot, error) {
	var m contract.ModelSnapshot
	if !validBudgetID(route) || rev < 1 || !validJobText(model) {
		return m, contract.ErrConnectionNotFound
	}
	err := s.db.Pool.QueryRow(ctx, `SELECT m.connection_id::text,m.connection_revision,m.model,m.observed_at,
        m.streaming,m.tools,m.structured_output,m.usage_support,m.context_limit
        FROM ai_models m JOIN ai_connections c ON c.id=m.connection_id AND c.revision=m.connection_revision
        JOIN ai_credentials k ON k.connection_id=c.id AND k.connection_revision=c.revision
        WHERE c.shared AND NOT c.revoked AND c.id=$1 AND c.revision=$2 AND m.model=$3`, route, rev, model).
		Scan(&m.RouteID, &m.RouteRev, &m.Model, &m.ObservedAt, &m.Streaming, &m.Tools, &m.StructuredOutput, &m.UsageSupport, &m.ContextLimit)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.ModelSnapshot{}, contract.ErrConnectionNotFound
	}
	m.ObservedAt = m.ObservedAt.UTC()
	return m, err
}

type threadAdmission struct {
	defaultRevision int64
	snapshot        *contract.Thread
	previous        string
	epoch           int64
	previousPin     string
	level           int
}

// AdmitThread commits the queue transition and private snapshot together.
// A nil snapshot keeps temporary conversation content out of PostgreSQL.
func (s *AIStore) AdmitThread(ctx context.Context, j contract.Job, t *contract.Thread, previous string, epoch int64) error {
	if previous != "" && previous != j.ID {
		return contract.ErrInvalidJob
	}
	return s.admitInvestigation(ctx, j, threadAdmission{snapshot: t, previous: previous, epoch: epoch})
}

// AdmitSelectedThread additionally pins the picker revision at launch. Later
// turns retain their original scope even if another default is selected.
func (s *AIStore) AdmitSelectedThread(ctx context.Context, j contract.Job, t *contract.Thread, revision int64) error {
	if revision < 1 || !j.Scope.ModelRead() {
		return contract.ErrInvalidJob
	}
	return s.admitInvestigation(ctx, j, threadAdmission{snapshot: t, defaultRevision: revision})
}

// AdmitHandoff replaces a waiting agent only if its pin, queue slot and
// snapshot can all advance in a single transaction.
func (s *AIStore) AdmitHandoff(ctx context.Context, j contract.Job, t *contract.Thread, previous string, epoch int64, previousPin string, level int) error {
	if previous == "" || previous == j.ID || !validBudgetID(previousPin) {
		return contract.ErrInvalidJob
	}
	return s.admitInvestigation(ctx, j, threadAdmission{snapshot: t, previous: previous, epoch: epoch, previousPin: previousPin, level: level})
}

func (s *AIStore) admitInvestigation(ctx context.Context, j contract.Job, a threadAdmission) error {
	t, previous, epoch := a.snapshot, a.previous, a.epoch
	q := j.Scope
	if j.Pool != "interactive" || !validBudgetID(q.InvestigationID) || j.InputRef != q.InvestigationID ||
		previous == "" && epoch != 0 || previous != "" && (!validBudgetID(previous) || epoch < 1) {
		return contract.ErrInvalidJob
	}
	if t != nil && (t.ID != q.InvestigationID || t.ClusterID != q.ClusterID || t.OwnerID != q.ActorID || (t.Revision == 0) != (previous == "")) {
		return contract.ErrInvalidJob
	}
	_, err := s.enqueueJob(ctx, j, &a)
	return err
}

// Release the previous agent's waiting slot before checking queue capacity.
// Any failure, including a stale snapshot, rolls the cancellation back.
func (s *AIStore) waitingThread(ctx context.Context, tx pgx.Tx, j contract.Job, a threadAdmission) error {
	var c []byte
	var v int
	var deadline time.Time
	q := j.Scope
	err := tx.QueryRow(ctx, `SELECT deadline,ciphertext,key_version FROM ai_jobs
        WHERE id=$1 AND owner_id=$2 AND pool='interactive' AND status='waiting'
        AND epoch=$3 AND attempt_id IS NULL AND operation_id IS NULL FOR UPDATE`,
		a.previous, q.ActorID, a.epoch).Scan(&deadline, &c, &v)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.ErrConflict
	}
	if err != nil {
		return err
	}
	old, err := s.decodeJob(q.ActorID, a.previous, "interactive", deadline, c, v)
	if err != nil {
		return err
	}
	if hasReadSelection(old.Scope) || hasReadSelection(q) {
		return contract.ErrDispatchDenied
	}
	if old.Scope.AgentPin != a.previousPin || old.Scope.SessionID != q.SessionID || old.Scope.InvestigationID != q.InvestigationID ||
		old.Scope.ClusterID != q.ClusterID || old.Scope.BindingID != q.BindingID || old.Scope.Generation != q.Generation {
		return contract.ErrConflict
	}
	tag, err := tx.Exec(ctx, `UPDATE ai_jobs SET status='canceled',consent_wake=NULL,waiting_since=NULL
        WHERE id=$1 AND deadline>clock_timestamp() AND (`+liveWait+`)`, a.previous)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return setAgentRun(ctx, tx, j.Scope, a.previousPin, j.Deadline, a.level)
}
