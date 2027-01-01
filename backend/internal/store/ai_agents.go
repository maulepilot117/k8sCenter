package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const agentColumns = `SELECT a.id,a.owner_id,coalesce(a.active,0),r.revision,r.state,r.publisher_id,
 coalesce(r.operation_id::text,''),r.disable_epoch,r.created_at,r.ciphertext,coalesce(r.key_version,0)
 FROM ai_agents a JOIN ai_agent_revisions r ON r.agent_id=a.id `

// AgentModel reads only observed capabilities bound to this exact connection
// revision. A missing row or unknown required feature is never an approval.
func (s *AIStore) AgentModel(ctx context.Context, route string, revision int64, model string, needsTools bool) (bool, error) {
	return agentModel(ctx, s.db.Pool, route, revision, model, needsTools)
}

func agentModel(ctx context.Context, db connectionReader, route string, revision int64, model string, needsTools bool) (bool, error) {
	var ok bool
	err := db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM ai_models
        WHERE connection_id=$1 AND connection_revision=$2 AND model=$3
          AND streaming IS TRUE AND context_limit>0 AND (NOT $4 OR tools IS TRUE))`,
		route, revision, model, needsTools).Scan(&ok)
	return ok, err
}

func agentBinding(a contract.AgentRevision) RecordBinding {
	return RecordBinding{a.OwnerID, a.ID, "ai_agent_revisions", a.Revision}
}

func (s *AIStore) scanAgent(row pgx.Row) (contract.AgentRevision, error) {
	var a, zero contract.AgentRevision
	var c []byte
	var version int
	err := row.Scan(&a.ID, &a.OwnerID, &a.ActiveRev, &a.Revision, &a.State, &a.PublisherID, &a.OperationID, &a.DisableEpoch, &a.CreatedAt, &c, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return zero, contract.ErrAgentNotFound
	}
	if err != nil {
		return zero, err
	}
	a.CreatedAt = a.CreatedAt.UTC()
	if version == 0 {
		seed, ok := contract.BuiltinAgent(a.ID)
		if !ok || a.Revision != 1 || a.OwnerID != "system" {
			return zero, errAIRecord
		}
		a.Config = seed.Config
		a.Action = seed.Action
		return a, nil
	}
	data, err := s.Open(agentBinding(a), c, version)
	if err != nil {
		return zero, err
	}
	defer clear(data)
	var saved contract.AgentRevision
	if json.Unmarshal(data, &saved) != nil || saved.ID != a.ID || saved.OwnerID != a.OwnerID || saved.PublisherID != a.PublisherID ||
		saved.State != a.State || saved.OperationID != a.OperationID || saved.Revision != a.Revision || saved.DisableEpoch != a.DisableEpoch {
		return zero, errAIRecord
	}
	// A rollback can persist an encrypted copy of the old built-in seed.
	// Normalize only that exact seed. Never trust a changed selector or tool.
	if seed, ok := contract.BuiltinAgent(saved.ID); ok && saved.OwnerID == "system" && saved.Config.MaxSeconds == 120 {
		legacy := seed.Config
		legacy.MaxSeconds = 120
		if reflect.DeepEqual(saved.Config, legacy) {
			saved.Config = seed.Config
		}
	}
	saved.ActiveRev, saved.CreatedAt = a.ActiveRev, a.CreatedAt
	return saved, nil
}

// Revision zero is the administration head, which may be an unpublished draft.
func (s *AIStore) Agent(ctx context.Context, id string, rev int64) (contract.AgentRevision, error) {
	return s.scanAgent(s.db.Pool.QueryRow(ctx, agentColumns+"WHERE a.id=$1 AND r.revision=coalesce(nullif($2::bigint,0),a.head)", id, rev))
}

// Agents pages the catalog by insertion order, or an agent's immutable
// history in reverse revision order. Both use a zero-based page offset.
func (s *AIStore) Agents(ctx context.Context, id string, limit int, offset int64) ([]contract.AgentRevision, error) {
	if limit < 1 || limit > 100 || offset < 0 || offset > 1_000_000 {
		return nil, contract.ErrInvalidAgent
	}
	query := agentColumns + "WHERE r.revision=a.head ORDER BY a.seq LIMIT $1 OFFSET $2"
	args := []any{limit, offset}
	if id != "" {
		query = agentColumns + "WHERE a.id=$3 ORDER BY r.revision DESC LIMIT $1 OFFSET $2"
		if offset > 0 {
			// SaveAgent appends exactly head+1 in the same transaction and
			// history is immutable. Seek from this statement's head snapshot
			// so concurrent publications retain numbered-page semantics.
			query = agentColumns + "WHERE a.id=$3 AND r.revision <= (SELECT head FROM ai_agents WHERE id=$3) - $2::bigint ORDER BY r.revision DESC LIMIT $1"
		}
		args = append(args, id)
	}
	rows, err := s.db.Pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (contract.AgentRevision, error) { return s.scanAgent(row) })
}

// ActiveAgents resolves the publications hidden by drafts in one catalog page.
func (s *AIStore) ActiveAgents(ctx context.Context, ids []string) ([]contract.AgentRevision, error) {
	if len(ids) < 1 || len(ids) > 100 {
		return nil, contract.ErrInvalidAgent
	}
	rows, err := s.db.Pool.Query(ctx, agentColumns+"WHERE a.id=ANY($1) AND r.revision=a.active AND r.state='published'", ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (contract.AgentRevision, error) { return s.scanAgent(row) })
}

// PutPolicies locks the registration. ImportAIModel locks the connection
// before upserting observations. Hold both locks through activation and read
// the capabilities in a fresh READ COMMITTED snapshot after acquiring them.
func (s *AIStore) checkAgentPublication(ctx context.Context, tx pgx.Tx, a contract.AgentRevision, q contract.Scope) error {
	c := a.Config
	if q.AgentID != a.ID || q.AgentRev != a.Revision || q.ClusterID != c.ClusterID || q.BindingID != c.BindingID || q.PolicyRev < 1 ||
		q.RouteID != c.RouteID || q.RouteRev != c.RouteRev || q.Model != c.Model {
		return contract.ErrConflict
	}
	p, err := s.registration(ctx, tx, q.ClusterID, true)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.ErrConflict
	}
	if err != nil {
		return err
	}
	if p.BindingID != q.BindingID || p.Generation != q.Generation || p.Revision != q.PolicyRev {
		return contract.ErrConflict
	}
	var live bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM ai_connections c
 JOIN ai_credentials k ON k.connection_id=c.id AND k.connection_revision=c.revision
 WHERE c.id=$1 AND c.revision=$2 AND c.shared AND NOT c.revoked FOR SHARE OF c,k)`, c.RouteID, c.RouteRev).Scan(&live)
	if err != nil {
		return err
	}
	if !live {
		return contract.ErrConflict
	}
	compatible, err := agentModel(ctx, tx, c.RouteID, c.RouteRev, c.Model, len(c.Tools) > 0)
	if err != nil {
		return err
	}
	if !compatible || !q.ExpiresAt.After(time.Now()) {
		return contract.ErrConflict
	}
	return nil
}

// SaveAgent commits the immutable snapshot and both pointers together.
// The shared key-version lock also orders operation receipts across writers.
func (s *AIStore) SaveAgent(ctx context.Context, a contract.AgentRevision, expected int64, validated contract.Scope) (contract.AgentRevision, error) {
	var out contract.AgentRevision
	if !validBudgetID(a.OperationID) || !validJobText(a.PublisherID) || !validJobText(a.OwnerID) || !validJobText(a.ID) ||
		expected < 0 || a.Revision <= 0 || a.Revision != expected+1 {
		return out, contract.ErrInvalidAgent
	}
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		var used bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM ai_agent_tests WHERE actor_id=$1 AND operation_id=$2)", a.PublisherID, a.OperationID).Scan(&used); err != nil {
			return err
		}
		if used {
			return contract.ErrConflict
		}
		prior, err := s.scanAgent(tx.QueryRow(ctx, agentColumns+"WHERE r.publisher_id=$1 AND r.operation_id=$2", a.PublisherID, a.OperationID))
		if err == nil {
			if prior.ID != a.ID || prior.Revision != a.Revision || prior.State != a.State || prior.Action != a.Action || prior.SourceID != a.SourceID || prior.SourceRev != a.SourceRev || !reflect.DeepEqual(prior.Config, a.Config) {
				return contract.ErrConflict
			}
			out = prior
			return nil
		}
		if !errors.Is(err, contract.ErrAgentNotFound) {
			return err
		}
		var owner string
		var head, epoch, active int64
		err = tx.QueryRow(ctx, "SELECT owner_id,head,disable_epoch,coalesce(active,0) FROM ai_agents WHERE id=$1 FOR UPDATE", a.ID).Scan(&owner, &head, &epoch, &active)
		if errors.Is(err, pgx.ErrNoRows) {
			if expected != 0 || a.OwnerID != a.PublisherID || a.State == "disabled" {
				return contract.ErrConflict
			}
		} else if err != nil {
			return err
		} else if owner != a.OwnerID || head != expected {
			return contract.ErrConflict
		}
		switch a.State {
		case "published":
			if _, builtin := contract.BuiltinAgent(a.ID); !builtin {
				if err := s.checkAgentPublication(ctx, tx, a, validated); err != nil {
					return err
				}
			}
			active = a.Revision
		case "draft":
		case "disabled":
			if active == 0 {
				return contract.ErrConflict
			}
			active = 0
			epoch++
		default:
			return contract.ErrInvalidAgent
		}
		if a.DisableEpoch != epoch {
			return contract.ErrConflict
		}
		data, err := json.Marshal(a)
		if err != nil {
			return err
		}
		defer clear(data)
		c, v, err := ring.seal(agentBinding(a), data)
		if err != nil {
			return err
		}
		if expected == 0 {
			_, err = tx.Exec(ctx, "INSERT INTO ai_agents(id,owner_id,head,active) VALUES($1,$2,1,nullif($3::bigint,0))", a.ID, a.OwnerID, active)
		} else {
			_, err = tx.Exec(ctx, "UPDATE ai_agents SET head=$2,active=nullif($3::bigint,0),disable_epoch=$4 WHERE id=$1", a.ID, a.Revision, active, epoch)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO ai_agent_revisions(agent_id,revision,state,publisher_id,operation_id,disable_epoch,ciphertext,key_version)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, a.ID, a.Revision, a.State, a.PublisherID, a.OperationID, epoch, c, v)
		if err != nil {
			return err
		}
		out, err = s.scanAgent(tx.QueryRow(ctx, agentColumns+"WHERE a.id=$1 AND r.revision=a.head", a.ID))
		return err
	})
	if err != nil {
		return contract.AgentRevision{}, err
	}
	return out, nil
}

func (s *AIStore) RewrapAgents(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 1000 {
		return 0, contract.ErrInvalidAgent
	}
	count := 0
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		ring, err := s.lockGrantKeys(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, agentColumns+"WHERE r.key_version<$1 ORDER BY r.key_version,r.agent_id,r.revision LIMIT $2 FOR UPDATE OF r", ring.Active, limit)
		if err != nil {
			return err
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (contract.AgentRevision, error) { return s.scanAgent(row) })
		if err != nil {
			return err
		}
		for _, a := range batch {
			raw, err := json.Marshal(a)
			if err != nil {
				return err
			}
			c, v, err := ring.seal(agentBinding(a), raw)
			clear(raw)
			if err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, "UPDATE ai_agent_revisions SET ciphertext=$3,key_version=$4 WHERE agent_id=$1 AND revision=$2", a.ID, a.Revision, c, v); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// ClaimAgentTest serializes claims and revision writes under the same lock.
// A committed incomplete claim is deliberately not reusable after interruption.
func (s *AIStore) ClaimAgentTest(ctx context.Context, actor, op string, fp [32]byte) (int, bool, bool, error) {
	if !validJobText(actor) || !validBudgetID(op) {
		return 0, false, false, contract.ErrInvalidAgent
	}
	var n int
	var strict, replay bool
	err := s.queueTx(ctx, func(tx pgx.Tx) error {
		if _, err := s.lockGrantKeys(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO ai_agent_tests(actor_id,operation_id,fingerprint)
 SELECT $1,$2,$3 WHERE NOT EXISTS(SELECT FROM ai_agent_revisions WHERE publisher_id=$1 AND operation_id=$2)
 ON CONFLICT DO NOTHING`, actor, op, fp[:])
		if err != nil || tag.RowsAffected() == 1 {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT checked_targets,strict FROM ai_agent_tests
 WHERE actor_id=$1 AND operation_id=$2 AND fingerprint=$3 AND checked_targets IS NOT NULL`, actor, op, fp[:]).Scan(&n, &strict)
		if errors.Is(err, pgx.ErrNoRows) {
			return contract.ErrConflict
		}
		replay = err == nil
		return err
	})
	return n, strict, replay, err
}

func (s *AIStore) CompleteAgentTest(ctx context.Context, actor, op string, fp [32]byte, count int, strict bool) error {
	tag, err := s.db.Pool.Exec(ctx, `UPDATE ai_agent_tests SET checked_targets=$4,strict=$5
 WHERE actor_id=$1 AND operation_id=$2 AND fingerprint=$3 AND checked_targets IS NULL`, actor, op, fp[:], count, strict)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return nil
}
