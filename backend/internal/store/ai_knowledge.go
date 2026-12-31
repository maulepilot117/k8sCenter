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
	"strings"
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
	// Directory membership resolution can open a fresh connection per
	// source check. Bound each page without caching authorization decisions.
	size := 50
	if strings.HasPrefix(actor, "ldap:") {
		size = 8
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT id::text FROM ai_knowledge
	    WHERE cluster_id=$1 AND deleted_at IS NULL AND expires_at>statement_timestamp()
	    AND (owner_id=$2 OR $2=ANY(audience_users) OR audience_groups && $3::text[])
	    ORDER BY expires_at DESC,id LIMIT $4 OFFSET $5`, cluster, actor, groups, size, int(page)*size)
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

const knowledgeFields = `id::text,owner_id,cluster_id,binding_id::text,revision,expires_at,audience_users,audience_groups,source_ids,key_version,ciphertext`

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
	err := row.Scan(&index.ID, &index.OwnerID, &index.ClusterID, &index.BindingID, &index.Revision, &index.ExpiresAt, &index.Audience.Users, &index.Audience.Groups, &index.SourceIDs, &index.KeyVersion, &c)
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
	if m.ID != index.ID || m.OwnerID != index.OwnerID || m.ClusterID != index.ClusterID || scope.Binding != index.BindingID || m.Revision != index.Revision ||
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

const knowledgeBodySQL = "SELECT ciphertext,key_version,annotated FROM ai_knowledge_content WHERE id=$1 AND key_version=$2"

// Discussion stays inside the quota-charged encrypted body. The purpose
// distinguishes it from plain memory so a stale reader cannot expose a
// comment through an ordinary memory read or model dispatch.
type knowledgeBody struct {
	Content     string
	Annotations []knowledge.Annotation
}

func bodyBinding(m knowledge.Memory, scope []byte, annotated bool) RecordBinding {
	b := knowledgeBinding(m, scope)
	if annotated {
		b.Purpose += "/discussion"
	}
	return b
}

func (r aiKeyring) loadKnowledgeBody(row pgx.Row, m *knowledge.Memory) error {
	var c []byte
	var v int
	var annotated bool
	err := row.Scan(&c, &v, &annotated)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.ErrNoJob
	}
	if err != nil {
		return err
	}
	scope, err := encodeKnowledgeScope(*m)
	if err != nil {
		return err
	}
	raw, err := r.openKnowledge(bodyBinding(*m, scope, annotated), c, v)
	if err != nil {
		return err
	}
	defer clear(raw)
	m.KeyVersion = v
	if !annotated {
		m.Content, m.Annotations = string(raw), nil
		return nil
	}
	var b knowledgeBody
	if m.Kind != "share" || json.Unmarshal(raw, &b) != nil || len(b.Annotations) == 0 || len(b.Annotations) > knowledge.MaxAnnotations {
		return errAIRecord
	}
	m.Content, m.Annotations = b.Content, b.Annotations
	return nil
}

func (s *AIStore) LoadKnowledge(ctx context.Context, m knowledge.Memory) (knowledge.Memory, error) {
	ring, err := s.keyring()
	if err != nil {
		return knowledge.Memory{}, err
	}
	// Recheck under a share lock after external authorization. A concurrent
	// tombstone or correction must either precede this read or wait for it.
	err = s.queueTx(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT b.ciphertext,b.key_version,b.annotated FROM ai_knowledge k
		    JOIN ai_knowledge_content b USING(id,key_version)
		    WHERE k.cluster_id=$1 AND k.owner_id=$2 AND k.id=$3 AND k.revision=$4 AND k.binding_id=$5
		    AND k.deleted_at IS NULL AND k.expires_at>clock_timestamp() FOR SHARE OF k,b`,
			m.ClusterID, m.OwnerID, m.ID, m.Revision, m.BindingID)
		if err := ring.loadKnowledgeBody(row, &m); err != nil {
			return err
		}
		if !m.ExpiresAt.After(time.Now()) {
			return contract.ErrNoJob
		}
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
	author := m.OwnerID
	if n := len(m.Annotations); n != 0 {
		author = m.Annotations[n-1].AuthorID
	}
	if recorder != s || e.Action != "knowledge.write" || e.Phase != "outcome" || e.Outcome != "success" || e.Verdict != "allow" ||
		e.ActorID != author || e.ClusterID != m.ClusterID || e.Target != m.ID+"/"+strconv.FormatInt(m.Revision+1, 10) ||
		m.Revision == 0 && e.OperationID != m.ID {
		return knowledge.Memory{}, contract.ErrInvalidJob
	}
	return s.putKnowledge(ctx, m, &e)
}

func (s *AIStore) putKnowledge(ctx context.Context, m knowledge.Memory, outcome *contract.AuditEntry) (knowledge.Memory, error) {
	if n := len(m.Annotations); n > 0 {
		if m.Kind != "share" || m.Revision < 1 || outcome == nil || n > knowledge.MaxAnnotations {
			return knowledge.Memory{}, contract.ErrInvalidJob
		}
		note := m.Annotations[n-1]
		if note.AuthorID == "" || note.CreatedAt.IsZero() || len(note.Content) == 0 || len(note.Content) > knowledge.MaxAnnotationBytes {
			return knowledge.Memory{}, contract.ErrInvalidJob
		}
	}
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
			if n := len(m.Annotations); n != 0 {
				// A reader may only append one comment to the exact reviewed
				// snapshot. Never let a comment replace text or change access.
				if err := ring.loadKnowledgeBody(tx.QueryRow(ctx, knowledgeBodySQL, old.ID, old.KeyVersion), &old); err != nil {
					return err
				}
				if old.Content != m.Content || !slices.Equal(old.Annotations, m.Annotations[:n-1]) {
					return contract.ErrConflict
				}
			} else {
				// An owner correction resets discussion with the old audience.
				old.Audience, old.ExpiresAt = m.Audience, m.ExpiresAt
			}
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
	annotated := len(m.Annotations) > 0
	var payload []byte
	if annotated {
		payload, err = json.Marshal(knowledgeBody{m.Content, m.Annotations})
		if err != nil {
			return err
		}
	} else {
		payload = []byte(m.Content)
	}
	defer clear(payload)
	body, _, err := r.seal(bodyBinding(m, scope, annotated), payload)
	if err != nil {
		return err
	}
	query := `UPDATE ai_knowledge SET revision=$4,expires_at=$5,audience_users=coalesce($6::text[],'{}'),audience_groups=coalesce($7::text[],'{}'),
	    source_ids=coalesce($8::text[],'{}'),ciphertext=$9,key_version=$10
	    WHERE id=$1 AND owner_id=$2 AND cluster_id=$3 AND binding_id=$11 AND deleted_at IS NULL AND $5>clock_timestamp()`
	if create {
		query = `INSERT INTO ai_knowledge(id,owner_id,cluster_id,revision,expires_at,audience_users,audience_groups,source_ids,ciphertext,key_version,binding_id)
		    SELECT $1,$2,$3,$4,$5,coalesce($6::text[],'{}'),coalesce($7::text[],'{}'),coalesce($8::text[],'{}'),$9,$10,ai_binding_id
		    FROM clusters WHERE ai_binding_id=$11 AND (CASE WHEN is_local THEN 'local' ELSE id END)=$3
		    AND $5::timestamptz>clock_timestamp() ON CONFLICT DO NOTHING`
	}
	tag, err := tx.Exec(ctx, query, m.ID, m.OwnerID, m.ClusterID, m.Revision, m.ExpiresAt, m.Audience.Users, m.Audience.Groups, m.SourceIDs, metadata, v, m.BindingID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	_, err = tx.Exec(ctx, `INSERT INTO ai_knowledge_content(id,ciphertext,key_version,annotated) VALUES($1,$2,$3,$4)
	    ON CONFLICT(id) DO UPDATE SET ciphertext=excluded.ciphertext,key_version=excluded.key_version,annotated=excluded.annotated`, m.ID, body, v, annotated)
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
	type lockedRow struct {
		ID      string
		Version int
	}
	rows, err := tx.Query(ctx, `SELECT id::text,key_version FROM ai_knowledge WHERE key_version<$1
        AND deleted_at IS NULL AND expires_at>statement_timestamp() ORDER BY key_version,id LIMIT $2 FOR UPDATE`, ring.Active, limit)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowToStructByPos[lockedRow])
	if err != nil {
		return 0, err
	}
	// Keep the original row locks and transaction across all chunks.
	// Bound the decrypted working set even when rotating a thousand rows.
	for chunk := range slices.Chunk(ids, 8) {
		var batch pgx.Batch
		for _, row := range chunk {
			batch.Queue("SELECT "+knowledgeFields+" FROM ai_knowledge WHERE id=$1", row.ID)
			batch.Queue(knowledgeBodySQL+" FOR UPDATE", row.ID, row.Version)
		}
		results := tx.SendBatch(ctx, &batch)
		records := make([]knowledge.Memory, len(chunk))
		for i, row := range chunk {
			m, err := ring.knowledgeMeta(results.QueryRow())
			if err == nil && (m.ID != row.ID || m.KeyVersion != row.Version) {
				err = errAIRecord
			}
			if err == nil {
				err = ring.loadKnowledgeBody(results.QueryRow(), &m)
			}
			if err != nil {
				_ = results.Close()
				return 0, err
			}
			records[i] = m
		}
		if err := results.Close(); err != nil {
			return 0, err
		}
		for i := range records {
			if err := ring.writeKnowledge(ctx, tx, records[i], false); err != nil {
				return 0, err
			}
		}
		clear(records)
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
