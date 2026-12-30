package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// RollbackAIApprovalsMigration preserves all execution and related audit history.
func RollbackAIApprovalsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 55, "migrations/000055_ai_approvals.down.sql")
}

// ApprovalPlan accepts the exact preview digest for a new approval. Only
// reconciliation can read an already consumed plan, by omitting the digest.
func (s *AIStore) ApprovalPlan(ctx context.Context, owner, cluster, planID, digest string) (contract.Plan, error) {
	var p contract.Plan
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		var err error
		p, err = s.readApprovalPlan(ctx, tx, owner, cluster, planID, digest)
		if err != nil {
			return err
		}
		current, err := s.registration(ctx, tx, cluster, false)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConflict
		}
		if err != nil {
			return err
		}
		if current.BindingID != p.Scope.BindingID || current.Generation != p.Scope.Generation {
			return contract.ErrConflict
		}
		return nil
	})
	if err != nil {
		return contract.Plan{}, err
	}
	return p, nil
}

func (s *AIStore) readApprovalPlan(ctx context.Context, tx pgx.Tx, owner, cluster, planID, digest string) (contract.Plan, error) {
	p, err := s.readLockedPlan(ctx, tx, owner, cluster, planID, digest == "")
	if err != nil {
		return contract.Plan{}, err
	}
	if p.Advisory || !p.ApprovalEligible || digest != "" && digest != p.Digest {
		return contract.Plan{}, contract.ErrConflict
	}
	if p.ConversationJobID != "" {
		if expected, err := contract.ScaleDigest(p); err != nil || expected != p.Digest {
			return contract.Plan{}, contract.ErrConflict
		}
	}
	return p, nil
}

// ReviewPlan also accepts advisory previews. Callers must reauthorize access
// to the saved scope and each source before disclosing the review.
func (s *AIStore) ReviewPlan(ctx context.Context, owner, session, cluster, planID string) (contract.Plan, error) {
	var p contract.Plan
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		var err error
		p, err = s.readLockedPlan(ctx, tx, owner, cluster, planID, false)
		if err != nil {
			return err
		}
		if session == "" || p.Scope.SessionID != session {
			return contract.ErrConflict
		}
		return nil
	})
	if err != nil {
		return contract.Plan{}, err
	}
	return p, nil
}

// RejectPlan takes the same plan lock as ConsumeApproval. No write grant is
// needed to retire one's own preview, even if the policy has since changed.
func (s *AIStore) RejectPlan(ctx context.Context, owner, session, cluster, planID, digest string) error {
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		p, err := s.readLockedPlan(ctx, tx, owner, cluster, planID, false)
		if err != nil {
			return err
		}
		if session == "" || p.Scope.SessionID != session || digest != p.Digest {
			return contract.ErrConflict
		}
		tag, err := tx.Exec(ctx, `UPDATE ai_plan_items SET status='skipped',revision=revision+1,updated_at=clock_timestamp()
			WHERE plan_id=$1 AND status='pending'`, planID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != int64(len(p.Items)) {
			return contract.ErrConflict
		}
		return nil
	})
}

// Take a new snapshot after FOR UPDATE. An approval may have committed
// while we waited, even if every item is still pending. Rejection leaves
// skipped items without an approval. Only reconciliation reads consumed plans.
func planState(ctx context.Context, tx pgx.Tx, planID string, reconcile bool) (time.Time, error) {
	var now time.Time
	var consumed, pending bool
	err := tx.QueryRow(ctx, `SELECT clock_timestamp(),EXISTS(SELECT FROM ai_approvals WHERE plan_id=$1),
		coalesce(bool_and(status='pending'),false) FROM ai_plan_items WHERE plan_id=$1`, planID).Scan(&now, &consumed, &pending)
	if err != nil {
		return now, err
	}
	if consumed != reconcile || !reconcile && !pending {
		return now, contract.ErrConflict
	}
	return now, nil
}

func (s *AIStore) readLockedPlan(ctx context.Context, tx pgx.Tx, owner, cluster, planID string, reconcile bool) (contract.Plan, error) {
	var zero, header contract.Plan
	if !validBudgetID(planID) || owner == "" || cluster == "" {
		return zero, contract.ErrConflict
	}
	header.ID, header.Initiator = planID, owner
	var c []byte
	var version int
	err := tx.QueryRow(ctx, `SELECT operation_id::text,revision,encode(digest,'hex'),created_at,expires_at,ciphertext,key_version,approval_eligible
		FROM ai_plans WHERE id=$1 AND owner_id=$2 AND ciphertext IS NOT NULL
		FOR UPDATE`, planID, owner).Scan(&header.OperationID, &header.Revision, &header.Digest, &header.CreatedAt, &header.ExpiresAt, &c, &version, &header.ApprovalEligible)
	if errors.Is(err, pgx.ErrNoRows) {
		return zero, contract.ErrConflict
	}
	if err != nil {
		return zero, err
	}
	now, err := planState(ctx, tx, planID, reconcile)
	if err != nil {
		return zero, err
	}
	if !header.ExpiresAt.After(now) {
		return zero, contract.ErrConflict
	}
	data, err := s.Open(planBinding(header), c, version)
	if err != nil {
		return zero, err
	}
	defer clear(data)
	var saved storedPlan
	if json.Unmarshal(data, &saved) != nil {
		return zero, errAIRecord
	}
	saved.Scope.Groups = saved.Groups
	p := saved.Plan
	if p.ID != header.ID || p.OperationID != header.OperationID || p.Revision != header.Revision || p.Digest != header.Digest ||
		p.Initiator != owner || p.Scope.ActorID != owner || p.Scope.ClusterID != cluster || p.ApprovalEligible != header.ApprovalEligible ||
		!p.CreatedAt.Truncate(time.Microsecond).Equal(header.CreatedAt) || !p.ExpiresAt.Truncate(time.Microsecond).Equal(header.ExpiresAt) ||
		!contract.ValidBudgetScope(p.Scope, now) || len(p.Items) < 1 || len(p.Items) > 2 {
		return zero, contract.ErrConflict
	}
	return p, nil
}

// Only the prehash reaches receipt queries. Persist only the operation-specific
// digest so the approval table cannot link sessions across operations.
func scaleSessionKey(ctx context.Context) (string, []byte) {
	u, ok := auth.UserFromContext(ctx)
	if !ok || u == nil || u.ID == "" || u.Scope != "" || u.SessionID == "" {
		return "", nil
	}
	key := sha256.Sum256([]byte("ai-scale-receipt:v1\x00" + u.ID + "\x00" + u.SessionID))
	return u.ID, key[:]
}

func scaleSessionHash(ctx context.Context, owner, operation string) []byte {
	actor, key := scaleSessionKey(ctx)
	id, err := uuid.Parse(operation)
	if err != nil || actor != owner || key == nil {
		return nil
	}
	// Matches PostgreSQL sha256(uuid_send(operation_id) || key).
	sum := sha256.Sum256(append(id[:], key...))
	return sum[:]
}

// ConsumeApproval commits the single-use intent before any external write.
// Follow SavePlan's lock order so policy changes and rotation cannot race
// the final snapshot check. The insert trigger checks expiry once more.
func (s *AIStore) ConsumeApproval(ctx context.Context, p contract.Plan, id uuid.UUID) error {
	if id.Version() != 4 || id.Variant() != uuid.RFC4122 || p.Digest == "" {
		return contract.ErrConflict
	}
	q := p.Scope
	var binding []byte
	if p.ConversationJobID != "" {
		u, _ := auth.UserFromContext(ctx)
		if u == nil || u.SessionID != q.SessionID {
			return contract.ErrConflict
		}
		binding = scaleSessionHash(ctx, p.Initiator, id.String())
		if binding == nil {
			return contract.ErrConflict
		}
	}
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		if _, err := s.lockGrantKeys(ctx, tx); err != nil {
			return err
		}
		current, err := s.registration(ctx, tx, q.ClusterID, true)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConflict
		}
		if err != nil {
			return err
		}
		if current.BindingID != q.BindingID || current.Generation != q.Generation || current.Revision != q.PolicyRev {
			return contract.ErrConflict
		}
		saved, err := s.readApprovalPlan(ctx, tx, p.Initiator, q.ClusterID, p.ID, p.Digest)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(saved, p) {
			return contract.ErrConflict
		}

		rows, err := tx.Query(ctx, `SELECT position,operation_id::text,status FROM ai_plan_items WHERE plan_id=$1 ORDER BY position FOR UPDATE`, p.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		i := 0
		for rows.Next() {
			var position int
			var itemID, status string
			if err := rows.Scan(&position, &itemID, &status); err != nil {
				return err
			}
			if i >= len(p.Items) || position != i+1 || itemID != p.Items[i].OperationID || status != "pending" {
				return contract.ErrConflict
			}
			i++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if i != len(p.Items) {
			return contract.ErrConflict
		}

		// A grant-free claim is only possible for an exact conversational
		// scale plan. Recheck the saved selection under the registration lock.
		if p.GrantID == "" {
			if p.ConversationJobID == "" || !q.ModelRead() || q.Intent != "investigate" {
				return contract.ErrConflict
			}
			a, _, err := s.resolveModelTx(ctx, tx, q.ActorID, q.ClusterID, q.AccessID, false)
			if err != nil {
				return err
			}
			if !a.MatchesRead(q) {
				return contract.ErrConflict
			}
		}
		tag, err := tx.Exec(ctx, `INSERT INTO ai_approvals(plan_id,plan_revision,approver_id,operation_id,digest,cluster_id,cluster_generation,binding_id,scale_session_hash)
			SELECT id,revision,owner_id,$2,digest,$3,$4,$5,$12 FROM ai_plans WHERE id=$1
			AND EXISTS(SELECT FROM ai_pause WHERE singleton AND NOT paused FOR SHARE)
			AND EXISTS(SELECT FROM ai_policies p WHERE p.binding_id=$5 AND
				CASE WHEN $6::text='' THEN NOT EXISTS(SELECT FROM ai_export_grants WHERE policy_id=p.id)
				ELSE EXISTS(SELECT FROM ai_export_grants g WHERE g.policy_id=p.id AND g.id=$6::text::uuid
					AND g.route_id=$7 AND g.route_revision=$8 AND g.expires_at>clock_timestamp()) END)
			AND EXISTS(SELECT FROM ai_agents a JOIN ai_agent_revisions r ON r.agent_id=a.id
				WHERE a.id=$9 AND r.revision=$10 AND r.state='published' AND a.active>=r.revision AND a.disable_epoch=r.disable_epoch)
			AND EXISTS(SELECT 1`+liveConnections+` AND c.id=$7::text::uuid AND c.revision=$8 AND k.connection_id IS NOT NULL
				AND (c.shared OR c.owner_id=$11))`, p.ID, id, q.ClusterID, q.Generation, q.BindingID, p.GrantID,
			q.RouteID, q.RouteRev, q.AgentID, q.AgentRev, p.Initiator, binding)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return contract.ErrConflict
		}
		return nil
	})
	if isPgError(err, pgUniqueViolation) || isPgError(err, "P0001") {
		return contract.ErrConflict
	}
	return err
}

// SetApprovalItem is a compare-and-set. Only the first unfinished item
// may start. A failed preflight can stop the plan before it starts.
func (s *AIStore) SetApprovalItem(ctx context.Context, id uuid.UUID, item contract.OperationItem) error {
	if !validBudgetID(item.OperationID) || item.ReceiptID != "" && item.ReceiptID != item.OperationID {
		return contract.ErrConflict
	}
	var changed bool
	err := s.db.Pool.QueryRow(ctx, `WITH changed AS (
		UPDATE ai_plan_items i SET status=$3,receipt_id=coalesce(nullif($4,'')::uuid,i.receipt_id),
			object_uid=nullif($5,''),revision=i.revision+1,updated_at=clock_timestamp()
		FROM ai_approvals a JOIN ai_plans p ON p.id=a.plan_id
		WHERE a.operation_id=$1 AND a.cluster_id IS NOT NULL AND i.plan_id=a.plan_id AND i.operation_id=$2
			AND ($3<>'running' OR EXISTS(SELECT FROM ai_pause WHERE singleton AND NOT paused FOR SHARE))
			AND ((i.status='pending' AND ($3='failed' OR ($3='running' AND p.expires_at>clock_timestamp())))
				OR (i.status='running' AND $3 IN ('succeeded','failed','uncertain','diverged')))
			AND NOT EXISTS(SELECT FROM ai_plan_items prev WHERE prev.plan_id=i.plan_id AND prev.position<i.position AND prev.status<>'succeeded')
		RETURNING i.plan_id,i.position
	), skipped AS (
		UPDATE ai_plan_items i SET status='skipped',revision=i.revision+1,updated_at=clock_timestamp()
		FROM changed c WHERE i.plan_id=c.plan_id AND i.position>c.position AND i.status='pending'
			AND $3 IN ('failed','uncertain','diverged')
	) SELECT EXISTS(SELECT FROM changed)`, id, item.OperationID, item.Status, item.ReceiptID, item.UID).Scan(&changed)
	if err != nil {
		return err
	}
	if !changed {
		return contract.ErrConflict
	}
	return nil
}

// ApprovalOperation returns metadata only, even after PurgePlans has
// erased the encrypted preview. One snapshot covers the ordered results.
func (s *AIStore) ApprovalOperation(ctx context.Context, owner, cluster, id string) (contract.Operation, error) {
	var zero, op contract.Operation
	if !validBudgetID(id) {
		return zero, contract.ErrConflict
	}
	rows, err := s.db.Pool.Query(ctx, `SELECT a.plan_id::text,a.cluster_generation,i.operation_id::text,i.status,
		coalesce(i.receipt_id::text,''),coalesce(i.object_uid,'')
		FROM ai_approvals a JOIN ai_plan_items i ON i.plan_id=a.plan_id
		JOIN clusters c ON c.ai_binding_id=a.binding_id
		WHERE a.approver_id=$1 AND a.cluster_id=$2 AND a.operation_id=$3
            AND (a.scale_session_hash IS NULL OR a.scale_session_hash=$5)
			AND c.id=CASE WHEN $2='local' THEN $4 ELSE $2 END AND c.is_local=($2='local')
			AND CASE WHEN c.is_local THEN a.cluster_generation='local' ELSE c.created_at=a.cluster_generation::timestamptz END
		ORDER BY i.position`, owner, cluster, id, s.localID, scaleSessionHash(ctx, owner, id))
	if err != nil {
		return zero, err
	}
	defer rows.Close()
	op.ID, op.ClusterID = id, cluster
	for rows.Next() {
		var item contract.OperationItem
		if err := rows.Scan(&op.PlanID, &op.Generation, &item.OperationID, &item.Status, &item.ReceiptID, &item.UID); err != nil {
			return zero, err
		}
		op.Items = append(op.Items, item)
	}
	if err := rows.Err(); err != nil {
		return zero, err
	}
	if len(op.Items) == 0 {
		return zero, contract.ErrConflict
	}
	return op, nil
}
