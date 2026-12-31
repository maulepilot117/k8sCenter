package store

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Scope.Groups is excluded from wire JSON, but is part of the private record.
type storedPlan struct {
	contract.Plan
	Groups []string
}

func planBinding(p contract.Plan) RecordBinding {
	return RecordBinding{p.Initiator, p.ID, "ai_plans", p.Revision}
}

// SavePlan consumes a server-validated preview, never a browser-supplied Plan.
// Serialize with grant replacement, agent publication, connection changes and
// key rotation. A retry must still pass today's registration and policy checks.
func (s *AIStore) SavePlan(ctx context.Context, p contract.Plan) (contract.Plan, error) {
	var out contract.Plan
	q := p.Scope
	scale := p.ConversationJobID != ""
	if scale && (p.ConversationRevision < 1 || !validBudgetID(p.ConversationJobID) || !validBudgetID(q.InvestigationID) ||
		len(p.Items) != 1 || len(q.Targets) != 1 || q.Targets[0] != q.ContextTarget) {
		return out, contract.ErrConflict
	}
	simple := hasReadSelection(q)
	if simple {
		if !scale || p.GrantID != "" || !q.ModelRead() || q.Intent != "investigate" {
			return out, contract.ErrConflict
		}
	} else if !validBudgetID(p.GrantID) || q.AgentID != "deployment" {
		return out, contract.ErrConflict
	}
	digest, err := hex.DecodeString(p.Digest)
	if err != nil || len(digest) != 32 || !validBudgetID(p.ID) || !validBudgetID(p.OperationID) ||
		!validBudgetID(q.RouteID) || p.Revision != 1 ||
		!validJobText(p.Initiator) || p.Initiator != q.ActorID ||
		len(p.Items) < 1 || len(p.Items) > 2 || p.Advisory && p.ApprovalEligible ||
		!p.ExpiresAt.After(p.CreatedAt) || p.ExpiresAt.Sub(p.CreatedAt) > 5*time.Minute ||
		p.ExpiresAt.After(q.ExpiresAt) {
		return out, contract.ErrConflict
	}
	// json.Marshal compacts RawMessage. Require the planner's exact canonical
	// request so a successful replay can never return different request bytes.
	for _, item := range p.Items {
		if (item.Verb == "scale") != scale || (item.Scale != nil) != scale || scale &&
			(item.ExpectedAbsence || item.UID == "" || item.ResourceVersion == "" || item.Target+"/"+item.UID != q.ContextTarget ||
				item.Scale.Current < 0 || item.Scale.Desired < 0) {
			return out, contract.ErrConflict
		}
		id, err := uuid.Parse(item.OperationID)
		if err != nil || id.String() != item.OperationID || id.Version() != 4 || id.Variant() != uuid.RFC4122 {
			return out, contract.ErrConflict
		}
		body, err := json.Marshal(item.Request)
		if err != nil || !bytes.Equal(body, item.Request) || len(item.DryRun) == 0 && !p.Advisory {
			return out, contract.ErrConflict
		}
	}
	if scale {
		// Validate the submitted deadline and digest before any retry normalization.
		if expected, err := contract.ScaleDigest(p); err != nil || expected != p.Digest {
			return out, contract.ErrConflict
		}
	}
	data, err := json.Marshal(storedPlan{p, q.Groups})
	// Leave room for envelope metadata and base64 expansion within 16 MiB.
	if err != nil || len(data) > 11<<20 {
		return out, contract.ErrConflict
	}
	defer clear(data)
	err = s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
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
		var now time.Time
		var live bool
		if simple {
			// Resolve the current audience, payer and template under the registration lock.
			a, _, err := s.resolveModelTx(ctx, tx, q.ActorID, q.ClusterID, q.AccessID, false)
			if err != nil {
				return err
			}
			if !a.MatchesRead(q) {
				return contract.ErrConflict
			}
			err = tx.QueryRow(ctx, `SELECT clock_timestamp(),NOT EXISTS(SELECT FROM ai_export_grants WHERE policy_id=$1)
				AND EXISTS(SELECT FROM ai_agents a JOIN ai_agent_revisions r ON r.agent_id=a.id
				WHERE a.id=$2 AND r.revision=$3 AND r.state='published' AND a.active>=r.revision AND a.disable_epoch=r.disable_epoch)`,
				a.PolicyID, q.AgentID, q.AgentRev).Scan(&now, &live)
			if err != nil {
				return err
			}
		} else {
			err = tx.QueryRow(ctx, `SELECT clock_timestamp(),
			EXISTS(SELECT FROM ai_policies p JOIN ai_export_grants g ON g.policy_id=p.id
				WHERE p.binding_id=$1 AND g.id=$2 AND g.route_id=$3 AND g.route_revision=$4 AND g.expires_at>clock_timestamp())
			AND EXISTS(SELECT FROM ai_agents a JOIN ai_agent_revisions r ON r.agent_id=a.id
				WHERE a.id=$5 AND r.revision=$6 AND r.state='published' AND a.active>=r.revision AND a.disable_epoch=r.disable_epoch)
			AND EXISTS(SELECT 1`+liveConnections+` AND c.id=$3::text::uuid AND c.revision=$4 AND k.connection_id IS NOT NULL)`,
				q.BindingID, p.GrantID, q.RouteID, q.RouteRev, q.AgentID, q.AgentRev).Scan(&now, &live)
			if err != nil {
				return err
			}
		}
		expiry := p.ExpiresAt.Truncate(time.Microsecond)
		if !live || !contract.ValidBudgetScope(q, now) || !expiry.After(now) || expiry.After(now.Add(5*time.Minute)) {
			return contract.ErrConflict
		}

		prior, err := s.replayPlan(ctx, tx, p)
		if err == nil {
			out = prior
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		c, v, err := ring.seal(planBinding(p), data)
		if err != nil {
			return err
		}
		// Validation above caps the batch at one header and two items.
		// pgx executes these in order, in the existing transaction.
		var batch pgx.Batch
		batch.Queue(`INSERT INTO ai_plans(id,operation_id,owner_id,revision,digest,created_at,expires_at,approval_eligible,ciphertext,key_version)
            VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, p.ID, p.OperationID, p.Initiator, p.Revision, digest, p.CreatedAt, p.ExpiresAt, p.ApprovalEligible, c, v)
		for i, item := range p.Items {
			batch.Queue(`INSERT INTO ai_plan_items(plan_id,position,operation_id) VALUES ($1,$2,$3)`, p.ID, i+1, item.OperationID)
		}
		results := tx.SendBatch(ctx, &batch)
		for range batch.Len() {
			tag, err := results.Exec()
			if err != nil {
				_ = results.Close()
				return err
			}
			if tag.RowsAffected() != 1 {
				_ = results.Close()
				return contract.ErrConflict
			}
		}
		if err := results.Close(); err != nil {
			return err
		}
		out = p
		return nil
	})
	if isPgError(err, pgUniqueViolation) {
		err = contract.ErrConflict
	}
	if err != nil {
		return contract.Plan{}, err
	}
	return out, nil
}

// The digest covers normalized admission output. Keep the first preview's
// server-assigned metadata, immutable ID and original expiry on retries.
func (s *AIStore) replayPlan(ctx context.Context, tx pgx.Tx, p contract.Plan) (contract.Plan, error) {
	var prior, zero contract.Plan
	var c []byte
	var version int
	err := tx.QueryRow(ctx, `SELECT id::text,owner_id,revision,expires_at,ciphertext,coalesce(key_version,0)
		FROM ai_plans WHERE operation_id=$1 FOR UPDATE`, p.OperationID).Scan(&prior.ID, &prior.Initiator, &prior.Revision, &prior.ExpiresAt, &c, &version)
	if err != nil {
		return zero, err
	}
	// SELECT expressions can be evaluated before FOR UPDATE acquires the row.
	now, err := planState(ctx, tx, prior.ID, false)
	if err != nil {
		return zero, err
	}
	if !prior.ExpiresAt.After(now) || prior.Initiator != p.Initiator || prior.Revision != p.Revision {
		return zero, contract.ErrConflict
	}
	data, err := s.Open(planBinding(prior), c, version)
	if err != nil {
		return zero, err
	}
	defer clear(data)
	var saved storedPlan
	if json.Unmarshal(data, &saved) != nil || saved.ID != prior.ID || saved.Initiator != prior.Initiator || saved.Revision != prior.Revision || saved.OperationID != p.OperationID {
		return zero, errAIRecord
	}
	saved.Scope.Groups = saved.Groups
	if p.ConversationJobID != "" {
		// A later dry run has a later five-minute cap. Compare using the
		// authenticated original deadline without changing the stored plan.
		p.ExpiresAt = saved.ExpiresAt
		p.Digest, err = contract.ScaleDigest(p)
		if err != nil {
			return zero, contract.ErrConflict
		}
	}
	if saved.ConversationJobID != p.ConversationJobID || saved.ConversationRevision != p.ConversationRevision || saved.Digest != p.Digest || saved.GrantID != p.GrantID || saved.Advisory != p.Advisory || saved.ApprovalEligible != p.ApprovalEligible ||
		!reflect.DeepEqual(saved.Scope, p.Scope) || !reflect.DeepEqual(saved.Observations, p.Observations) ||
		len(saved.Items) != len(p.Items) || !saved.ExpiresAt.Truncate(time.Microsecond).Equal(prior.ExpiresAt) {
		return zero, contract.ErrConflict
	}
	for i, item := range saved.Items {
		if !reflect.DeepEqual(item.ForComparison(), p.Items[i].ForComparison()) {
			return zero, contract.ErrConflict
		}
	}
	return saved.Plan, nil
}

func (s *AIStore) PurgePlans(ctx context.Context) error {
	_, err := s.db.Pool.Exec(ctx, `UPDATE ai_plans SET ciphertext=NULL,key_version=NULL WHERE id IN (
		SELECT id FROM ai_plans WHERE ciphertext IS NOT NULL AND expires_at<=statement_timestamp()
		ORDER BY expires_at LIMIT 500 FOR UPDATE SKIP LOCKED)`)
	return err
}

// Process one potentially large snapshot at a time under the keyring lock.
func rewrapPlans(ctx context.Context, tx pgx.Tx, ring aiKeyring, limit int) (int, error) {
	rows, err := tx.Query(ctx, `SELECT id::text FROM ai_plans WHERE key_version<$1 AND expires_at>statement_timestamp()
		ORDER BY key_version,id LIMIT $2 FOR UPDATE`, ring.Active, limit)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		p := contract.Plan{ID: id}
		var version int
		var c []byte
		if err := tx.QueryRow(ctx, `SELECT owner_id,revision,key_version,ciphertext FROM ai_plans WHERE id=$1`, id).Scan(&p.Initiator, &p.Revision, &version, &c); err != nil {
			return 0, err
		}
		raw, err := Decrypt(c, ring.Keys[version])
		if err != nil {
			return 0, errAIRecord
		}
		data, err := unpackAIRecord(planBinding(p), raw, version)
		clear(raw)
		if err != nil {
			return 0, err
		}
		sealed, v, err := ring.seal(planBinding(p), data)
		clear(data)
		if err != nil {
			return 0, err
		}
		if _, err = tx.Exec(ctx, `UPDATE ai_plans SET ciphertext=$2,key_version=$3 WHERE id=$1`, id, sealed, v); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}
