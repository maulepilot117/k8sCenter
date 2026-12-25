package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
)

var _ knowledge.Store = (*AIStore)(nil)

func RollbackAIKnowledgeMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 60, "migrations/000060_ai_knowledge.down.sql")
}

// Scope and body have distinct purposes. Bind the body to the complete
// authorized metadata, including fields hidden from API serialization.
type knowledgeScope struct {
	knowledge.Memory
	Binding    string
	Provenance []knowledge.Source
}

func encodeKnowledgeScope(m knowledge.Memory) ([]byte, error) {
	m.Content = ""
	return json.Marshal(knowledgeScope{m, m.BindingID, m.Sources})
}

func knowledgeBinding(m knowledge.Memory, scope []byte) RecordBinding {
	b := RecordBinding{m.OwnerID, m.ID, "ai_knowledge", m.Revision}
	if scope != nil {
		digest := sha256.Sum256(scope)
		b.Purpose = "ai_knowledge_content/" + hex.EncodeToString(digest[:])
	}
	return b
}

// Candidate IDs stay internal. The caller must authorize all contributing
// scopes before loading any body, including for keyword matches.
func (s *AIStore) KnowledgeIDs(ctx context.Context, cluster, actor string, groups []string, page uint16) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT id::text FROM ai_knowledge
	    WHERE cluster_id=$1 AND deleted_at IS NULL AND expires_at>statement_timestamp()
	    AND (owner_id=$2 OR $2=ANY(audience_users) OR audience_groups && $3::text[])
	    ORDER BY expires_at DESC,id LIMIT 50 OFFSET $4`, cluster, actor, groups, int(page)*50)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Owner inventory cannot be pushed off the first page by incoming shares.
// A deleted cursor still works because it is just an exclusive lower bound.
func (s *AIStore) OwnedKnowledgeIDs(ctx context.Context, cluster, owner, after string) ([]string, error) {
	if after == "" {
		after = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT id::text FROM ai_knowledge
		WHERE cluster_id=$1 AND owner_id=$2 AND id>$3 AND deleted_at IS NULL AND expires_at>statement_timestamp()
		ORDER BY id LIMIT 50`, cluster, owner, after)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

const knowledgeFields = `id::text,owner_id,cluster_id,revision,expires_at,audience_users,audience_groups,source_ids,key_version,ciphertext`

func (r aiKeyring) openKnowledge(b RecordBinding, c []byte, v int) ([]byte, error) {
	raw, err := Decrypt(c, r.Keys[v])
	if err != nil {
		return nil, errAIRecord
	}
	defer clear(raw)
	return unpackAIRecord(b, raw, v)
}

func (r aiKeyring) knowledgeMeta(row pgx.Row) (knowledge.Memory, error) {
	var index knowledge.Memory
	var c []byte
	err := row.Scan(&index.ID, &index.OwnerID, &index.ClusterID, &index.Revision, &index.ExpiresAt, &index.Audience.Users, &index.Audience.Groups, &index.SourceIDs, &index.KeyVersion, &c)
	if errors.Is(err, pgx.ErrNoRows) {
		return knowledge.Memory{}, contract.ErrNoJob
	}
	if err != nil {
		return knowledge.Memory{}, err
	}
	raw, err := r.openKnowledge(knowledgeBinding(index, nil), c, index.KeyVersion)
	if err != nil {
		return knowledge.Memory{}, err
	}
	defer clear(raw)
	var scope knowledgeScope
	if json.Unmarshal(raw, &scope) != nil {
		return knowledge.Memory{}, errAIRecord
	}
	m := scope.Memory
	if m.ID != index.ID || m.OwnerID != index.OwnerID || m.ClusterID != index.ClusterID || m.Revision != index.Revision ||
		!m.ExpiresAt.Equal(index.ExpiresAt) || !slices.Equal(m.Audience.Users, index.Audience.Users) ||
		!slices.Equal(m.Audience.Groups, index.Audience.Groups) || !slices.Equal(m.SourceIDs, index.SourceIDs) || m.Content != "" {
		return knowledge.Memory{}, errAIRecord
	}
	m.BindingID, m.Sources, m.KeyVersion = scope.Binding, scope.Provenance, index.KeyVersion
	return m, nil
}

func (s *AIStore) KnowledgeMeta(ctx context.Context, cluster, id string) (knowledge.Memory, error) {
	ring, err := s.keyring()
	if err != nil {
		return knowledge.Memory{}, err
	}
	return ring.knowledgeMeta(s.db.Pool.QueryRow(ctx, `SELECT `+knowledgeFields+` FROM ai_knowledge
	    WHERE cluster_id=$1 AND id=$2 AND deleted_at IS NULL AND expires_at>clock_timestamp()`, cluster, id))
}

func (s *AIStore) LoadKnowledge(ctx context.Context, m knowledge.Memory) (knowledge.Memory, error) {
	scope, err := encodeKnowledgeScope(m)
	if err != nil {
		return knowledge.Memory{}, err
	}
	// Recheck under a share lock after external authorization. A concurrent
	// tombstone or correction must either precede this read or wait for it.
	err = s.queueTx(ctx, func(tx pgx.Tx) error {
		var c []byte
		var v int
		err := tx.QueryRow(ctx, `SELECT b.ciphertext,b.key_version FROM ai_knowledge k
		    JOIN ai_knowledge_content b USING(id,key_version)
		    WHERE k.cluster_id=$1 AND k.owner_id=$2 AND k.id=$3 AND k.revision=$4
		    AND k.deleted_at IS NULL AND k.expires_at>clock_timestamp() FOR SHARE OF k,b`,
			m.ClusterID, m.OwnerID, m.ID, m.Revision).Scan(&c, &v)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrNoJob
		}
		if err != nil {
			return err
		}
		body, err := s.Open(knowledgeBinding(m, scope), c, v)
		if err != nil {
			return err
		}
		defer clear(body)
		if !m.ExpiresAt.After(time.Now()) {
			return contract.ErrNoJob
		}
		m.Content, m.KeyVersion = string(body), v
		return nil
	})
	if err != nil {
		return knowledge.Memory{}, err
	}
	return m, nil
}

func (s *AIStore) PutKnowledge(ctx context.Context, m knowledge.Memory) (knowledge.Memory, error) {
	return s.putKnowledge(ctx, m, nil)
}

func (s *AIStore) PublishKnowledge(ctx context.Context, m knowledge.Memory, e contract.AuditEntry, recorder knowledge.Recorder) (knowledge.Memory, error) {
	// Only this exact recorder can commit an outcome on our transaction.
	if recorder != s || e.Action != "knowledge.write" || e.Phase != "outcome" || e.Outcome != "success" || e.Verdict != "allow" ||
		e.ActorID != m.OwnerID || e.ClusterID != m.ClusterID || e.Target != m.ID+"/"+strconv.FormatInt(m.Revision+1, 10) ||
		m.Revision == 0 && e.OperationID != m.ID {
		return knowledge.Memory{}, contract.ErrInvalidJob
	}
	return s.putKnowledge(ctx, m, &e)
}

func (s *AIStore) putKnowledge(ctx context.Context, m knowledge.Memory, outcome *contract.AuditEntry) (knowledge.Memory, error) {
	if !validBudgetID(m.ID) || !validJobText(m.OwnerID) || !validJobText(m.ClusterID) || m.Revision < 0 || m.Revision == math.MaxInt64 ||
		m.ObservedAt.IsZero() || len(m.Content) == 0 || len(m.Content) > 8192 || len(m.SourceIDs) > 8 || len(m.Sources) > 64 ||
		len(m.Audience.Users)+len(m.Audience.Groups) > 32 {
		return knowledge.Memory{}, contract.ErrInvalidJob
	}
	m.ObservedAt = m.ObservedAt.UTC().Truncate(time.Microsecond)
	if m.ExpiresAt.IsZero() {
		m.ExpiresAt = m.ObservedAt.Add(90 * 24 * time.Hour)
	}
	m.ExpiresAt = m.ExpiresAt.UTC().Truncate(time.Microsecond)
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		if m.Revision == 0 {
			if outcome != nil {
				// Serialize retries under the same writer lock. The indexed audit
				// record survives tombstone purge for at least a day, longer
				// than the one-hour validity of a client retry key.
				var used bool
				err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_audit_events
				    WHERE operation_id=$1 AND action='knowledge.write' AND phase='outcome' AND outcome='success')`, outcome.OperationID).Scan(&used)
				if err != nil {
					return err
				}
				if used {
					return contract.ErrConflict
				}
			}
			// Lock every live source until commit. An explicit concurrent delete
			// either wins first or tombstones the new share in its own transaction.
			for _, id := range m.SourceIDs {
				if !validBudgetID(id) {
					return contract.ErrInvalidJob
				}
				tag, err := tx.Exec(ctx, `SELECT id FROM ai_threads WHERE id=$1 AND owner_id=$2 AND cluster_id=$3
				    AND NOT quota_refused AND expires_at>clock_timestamp() FOR SHARE`, id, m.OwnerID, m.ClusterID)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return contract.ErrConflict
				}
			}
		} else {
			old, err := ring.knowledgeMeta(tx.QueryRow(ctx, `SELECT `+knowledgeFields+` FROM ai_knowledge WHERE
			    id=$1 AND owner_id=$2 AND cluster_id=$3 AND revision=$4 AND deleted_at IS NULL AND expires_at>clock_timestamp() FOR UPDATE`,
				m.ID, m.OwnerID, m.ClusterID, m.Revision))
			if errors.Is(err, contract.ErrNoJob) {
				return contract.ErrConflict
			}
			if err != nil {
				return err
			}
			if m.ExpiresAt.After(old.ExpiresAt) {
				return contract.ErrConflict
			}
			// Only audience, content and a shorter lifetime may change.
			old.Audience, old.ExpiresAt = m.Audience, m.ExpiresAt
			before, err := encodeKnowledgeScope(old)
			if err != nil {
				return err
			}
			after, err := encodeKnowledgeScope(m)
			if err != nil || !bytes.Equal(before, after) {
				return contract.ErrConflict
			}
		}
		m.Revision++
		m.KeyVersion = ring.Active
		if err := ring.writeKnowledge(ctx, tx, m, m.Revision == 1); err != nil {
			return err
		}
		if outcome != nil {
			return recordAudit(ctx, tx, *outcome)
		}
		return nil
	})
	if err != nil {
		return knowledge.Memory{}, err
	}
	return m, nil
}

// writeKnowledge also handles rotation under the key and row locks. Neither
// envelope becomes visible unless both fit the shared quota.
func (r aiKeyring) writeKnowledge(ctx context.Context, tx pgx.Tx, m knowledge.Memory, create bool) error {
	scope, err := encodeKnowledgeScope(m)
	if err != nil || len(scope) > 1<<20 {
		return contract.ErrInvalidJob
	}
	metadata, v, err := r.seal(knowledgeBinding(m, nil), scope)
	if err != nil {
		return err
	}
	body, _, err := r.seal(knowledgeBinding(m, scope), []byte(m.Content))
	if err != nil {
		return err
	}
	query := `UPDATE ai_knowledge SET revision=$4,expires_at=$5,audience_users=coalesce($6::text[],'{}'),audience_groups=coalesce($7::text[],'{}'),
	    source_ids=coalesce($8::text[],'{}'),ciphertext=$9,key_version=$10
	    WHERE id=$1 AND owner_id=$2 AND cluster_id=$3 AND deleted_at IS NULL AND $5>clock_timestamp()`
	if create {
		query = `INSERT INTO ai_knowledge(id,owner_id,cluster_id,revision,expires_at,audience_users,audience_groups,source_ids,ciphertext,key_version)
		    SELECT $1,$2,$3,$4,$5,coalesce($6::text[],'{}'),coalesce($7::text[],'{}'),coalesce($8::text[],'{}'),$9,$10
		    WHERE $5::timestamptz>clock_timestamp() ON CONFLICT DO NOTHING`
	}
	tag, err := tx.Exec(ctx, query, m.ID, m.OwnerID, m.ClusterID, m.Revision, m.ExpiresAt, m.Audience.Users, m.Audience.Groups, m.SourceIDs, metadata, v)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	_, err = tx.Exec(ctx, `INSERT INTO ai_knowledge_content(id,ciphertext,key_version) VALUES($1,$2,$3)
	    ON CONFLICT(id) DO UPDATE SET ciphertext=excluded.ciphertext,key_version=excluded.key_version`, m.ID, body, v)
	return err
}

func (s *AIStore) DeleteKnowledge(ctx context.Context, cluster, owner, id string, revision int64) error {
	tag, err := s.db.Pool.Exec(ctx, `UPDATE ai_knowledge SET deleted_at=clock_timestamp()
	    WHERE cluster_id=$1 AND owner_id=$2 AND id=$3 AND revision=$4 AND deleted_at IS NULL AND expires_at>clock_timestamp()`, cluster, owner, id, revision)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return nil
}

func (s *AIStore) PurgeKnowledge(ctx context.Context) error {
	_, err := s.db.Pool.Exec(ctx, `DELETE FROM ai_knowledge WHERE id IN (
	    SELECT id FROM ai_knowledge WHERE coalesce(deleted_at,expires_at)<=statement_timestamp()
	    ORDER BY coalesce(deleted_at,expires_at) LIMIT 100 FOR UPDATE SKIP LOCKED)`)
	return err
}

func rewrapKnowledge(ctx context.Context, tx pgx.Tx, ring aiKeyring, limit int) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id::text FROM ai_knowledge WHERE key_version<$1
	    AND deleted_at IS NULL AND expires_at>statement_timestamp() ORDER BY key_version,id LIMIT $2 FOR UPDATE`, ring.Active, limit)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		m, err := ring.knowledgeMeta(tx.QueryRow(ctx, "SELECT "+knowledgeFields+" FROM ai_knowledge WHERE id=$1", id))
		if err != nil {
			return 0, err
		}
		scope, err := encodeKnowledgeScope(m)
		if err != nil {
			return 0, err
		}
		var c []byte
		if err := tx.QueryRow(ctx, "SELECT ciphertext FROM ai_knowledge_content WHERE id=$1 AND key_version=$2", id, m.KeyVersion).Scan(&c); err != nil {
			return 0, err
		}
		body, err := ring.openKnowledge(knowledgeBinding(m, scope), c, m.KeyVersion)
		if err != nil {
			return 0, err
		}
		m.Content = string(body)
		clear(body)
		if err := ring.writeKnowledge(ctx, tx, m, false); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// CurrentKnowledge checks the authorized batch in a single snapshot so
// earlier hits cannot survive a correction or deletion during later checks.
func (s *AIStore) CurrentKnowledge(ctx context.Context, cluster string, ids []string) (map[string]int64, error) {
	if len(ids) > 50 {
		return nil, contract.ErrInvalidJob
	}
	live := make(map[string]int64, len(ids))
	if len(ids) == 0 {
		return live, nil
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT id::text,revision FROM ai_knowledge
        WHERE cluster_id=$1 AND id=ANY($2::uuid[]) AND deleted_at IS NULL
        AND expires_at>clock_timestamp()`, cluster, ids)
	if err != nil {
		return nil, err
	}
	var id string
	var revision int64
	_, err = pgx.ForEachRow(rows, []any{&id, &revision}, func() error {
		live[id] = revision
		return nil
	})
	if err != nil {
		return nil, err
	}
	return live, nil
}
