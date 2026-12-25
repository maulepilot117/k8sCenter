package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// RewrapJobs shares one batch limit across job inputs, events, threads, plans, monitors and knowledge, including
// terminal jobs. Load the keyring once under the same lock as Enqueue and Append.
func (s *AIStore) RewrapJobs(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 1000 {
		return 0, errors.New("invalid AI rewrap batch size")
	}
	type entry struct {
		Owner, JobID string
		Sequence     int64 // Zero identifies a job input. Events start at one.
		Version      int
		Ciphertext   []byte
	}
	count := 0
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT owner_id,id::text,0::bigint,key_version,ciphertext
			FROM ai_jobs j WHERE key_version<$1 ORDER BY key_version,j.id LIMIT $2 FOR UPDATE`, ring.Active, limit)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, pgx.RowToStructByPos[entry])
		if err != nil {
			return err
		}
		if remaining := limit - len(batch); remaining > 0 {
			rows, err := tx.Query(ctx, `SELECT j.owner_id,e.job_id::text,e.sequence,e.key_version,e.ciphertext
				FROM ai_job_events e JOIN ai_jobs j ON j.id=e.job_id
				WHERE e.key_version<$1 ORDER BY e.key_version,e.job_id,e.sequence LIMIT $2 FOR UPDATE OF e,j`, ring.Active, remaining)
			if err != nil {
				return err
			}
			batch, err = pgx.AppendRows(batch, rows, pgx.RowToStructByPos[entry])
			if err != nil {
				return err
			}
		}
		for _, row := range batch {
			binding := jobBinding(row.Owner, row.JobID)
			if row.Sequence > 0 {
				binding = RecordBinding{row.Owner, row.JobID, "ai_job_events", row.Sequence}
			}
			raw, err := Decrypt(row.Ciphertext, ring.Keys[row.Version])
			if err != nil {
				return errAIRecord
			}
			payload, err := unpackAIRecord(binding, raw, row.Version)
			clear(raw)
			if err != nil {
				return err
			}
			sealed, version, err := ring.seal(binding, payload)
			clear(payload)
			if err != nil {
				return err
			}
			var tag pgconn.CommandTag
			if row.Sequence == 0 {
				tag, err = tx.Exec(ctx, `UPDATE ai_jobs SET ciphertext=$1,key_version=$2
					WHERE id=$3 AND key_version=$4`, sealed, version, row.JobID, row.Version)
			} else {
				tag, err = tx.Exec(ctx, `UPDATE ai_job_events SET ciphertext=$1,key_version=$2
					WHERE job_id=$3 AND key_version=$4 AND sequence=$5`, sealed, version, row.JobID, row.Version, row.Sequence)
			}
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return contract.ErrConflict
			}
			count++
		}
		if remaining := limit - count; remaining > 0 {
			n, err := rewrapThreads(ctx, tx, ring, remaining)
			if err != nil {
				return err
			}
			count += n
		}
		if remaining := limit - count; remaining > 0 {
			n, err := rewrapPlans(ctx, tx, ring, remaining)
			if err != nil {
				return err
			}
			count += n
		}
		if remaining := limit - count; remaining > 0 {
			n, err := rewrapKnowledge(ctx, tx, ring, remaining)
			if err != nil {
				return err
			}
			count += n
		}
		if remaining := limit - count; remaining > 0 {
			n, err := rewrapMonitors(ctx, tx, ring, remaining)
			if err != nil {
				return err
			}
			count += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// Snapshots may each hold a full MiB. Lock only IDs as a batch and process
// one ciphertext at a time under the same rotation lock as RewrapJobs.
func rewrapThreads(ctx context.Context, tx pgx.Tx, ring aiKeyring, limit int) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id::text FROM ai_threads WHERE key_version<$1
        AND expires_at>statement_timestamp() ORDER BY key_version,id LIMIT $2 FOR UPDATE`, ring.Active, limit)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		t := contract.Thread{ID: id}
		var version int
		var c []byte
		if err := tx.QueryRow(ctx, `SELECT owner_id,cluster_id,revision,expires_at,key_version,ciphertext
            FROM ai_threads WHERE id=$1`, id).Scan(&t.OwnerID, &t.ClusterID, &t.Revision, &t.ExpiresAt, &version, &c); err != nil {
			return 0, err
		}
		binding := threadBinding(t)
		raw, err := Decrypt(c, ring.Keys[version])
		if err != nil {
			return 0, errAIRecord
		}
		data, err := unpackAIRecord(binding, raw, version)
		clear(raw)
		if err != nil {
			return 0, err
		}
		sealed, v, err := ring.seal(binding, data)
		clear(data)
		if err != nil {
			return 0, err
		}
		tag, err := tx.Exec(ctx, "UPDATE ai_threads SET key_version=$2,ciphertext=$3 WHERE id=$1 AND key_version=$4", id, v, sealed, version)
		if err != nil {
			return 0, err
		}
		if tag.RowsAffected() != 1 {
			return 0, contract.ErrConflict
		}
	}
	return len(ids), nil
}
