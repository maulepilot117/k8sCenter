package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// The unique owner/investigation pair survives session and cluster changes.
// The full fingerprint additionally ties a given pin to its exact scope.
func agentRunKey(q contract.Scope) ([]byte, []byte) {
	raw, _ := json.Marshal([2]string{q.ActorID, q.InvestigationID})
	key := sha256.Sum256(raw)
	raw, _ = json.Marshal(q)
	hash := sha256.Sum256(raw)
	return key[:], hash[:]
}

// SetAgentRun creates exactly one generation, or advances the current one.
// Delayed handoffs cannot restore a stale pin, extend a deadline or raise a ceiling.
func (s *AIStore) SetAgentRun(ctx context.Context, q contract.Scope, previous string, end time.Time, level int) error {
	if hasReadSelection(q) {
		if previous != "" || level != 1 || !q.ModelRead() {
			return contract.ErrDispatchDenied
		}
		// Validate the exact stored fingerprint and live selection together.
		// Roll back the pin if the choice changed during run creation.
		return s.queueTx(ctx, func(tx pgx.Tx) error {
			if err := setAgentRun(ctx, tx, q, previous, end, level); err != nil {
				return err
			}
			_, err := s.checkModelAccess(ctx, tx, q)
			return err
		})
	}
	return setAgentRun(ctx, s.db.Pool, q, previous, end, level)
}

// Both standalone pins and transactional handoffs enforce the same ceilings.
func setAgentRun(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, q contract.Scope, previous string, end time.Time, level int) error {
	if !validBudgetID(q.AgentPin) || !validJobText(q.ActorID) || !validJobText(q.InvestigationID) || previous == q.AgentPin || level < 1 || level > 3 || end.After(q.ExpiresAt) {
		return contract.ErrDispatchDenied
	}
	key, hash := agentRunKey(q)
	query := `INSERT INTO ai_agent_runs(run_key,scope_hash,pin,agent_id,revision,deadline,max_level)
 SELECT $1,$2,$3,$4,$5,$6,$7 WHERE $6::timestamptz>clock_timestamp()
 ON CONFLICT DO NOTHING`
	args := []any{key, hash, q.AgentPin, q.AgentID, q.AgentRev, end, level}
	if previous != "" {
		if !validBudgetID(previous) {
			return contract.ErrDispatchDenied
		}
		query = `UPDATE ai_agent_runs SET scope_hash=$2,pin=$3,agent_id=$4,revision=$5,deadline=$6,max_level=$7
 WHERE run_key=$1 AND pin=$8 AND deadline>=$6 AND max_level>=$7 AND $6>clock_timestamp()`
		args = append(args, previous)
	}
	tag, err := db.Exec(ctx, query, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return contract.ErrConflict
	}
	return nil
}

// ExpireAgentRun retains the investigation reservation so a later Pin cannot
// reset the budget. An already expired or superseded generation is a no-op.
func (s *AIStore) ExpireAgentRun(ctx context.Context, q contract.Scope) error {
	key, hash := agentRunKey(q)
	_, err := s.db.Pool.Exec(ctx, `UPDATE ai_agent_runs SET deadline=clock_timestamp()
 WHERE run_key=$1 AND scope_hash=$2 AND pin=$3 AND deadline>clock_timestamp()`, key, hash, q.AgentPin)
	return err
}

// CheckAgentRun also fences a stream when its agent is disabled and restored.
func (s *AIStore) CheckAgentRun(ctx context.Context, q contract.Scope) (time.Time, int, error) {
	var end time.Time
	var level int
	if !validBudgetID(q.AgentPin) {
		return end, 0, contract.ErrDispatchDenied
	}
	key, hash := agentRunKey(q)
	err := s.db.Pool.QueryRow(ctx, checkAgentRunSQL, key, hash, q.AgentPin, q.AgentID, q.AgentRev).Scan(&end, &level)
	if errors.Is(err, pgx.ErrNoRows) {
		return end, 0, contract.ErrDispatchDenied
	}
	return end, level, err
}

const checkAgentRunSQL = `SELECT r.deadline,r.max_level FROM ai_agent_runs r
 JOIN ai_agents a ON a.id=r.agent_id
 JOIN ai_agent_revisions v ON v.agent_id=r.agent_id AND v.revision=r.revision
 WHERE r.run_key=$1 AND r.scope_hash=$2 AND r.pin=$3 AND r.agent_id=$4 AND r.revision=$5
 AND r.deadline>clock_timestamp() AND v.state='published'
 AND a.active>=r.revision AND v.disable_epoch=a.disable_epoch`
