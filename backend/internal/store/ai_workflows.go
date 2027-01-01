package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	wf "github.com/kubecenter/kubecenter/internal/ai/workflow"
)

var _ wf.Store = (*AIStore)(nil)

func RollbackAIWorkflowsMigration(ctx context.Context, databaseURL string) error {
	return rollbackAI(ctx, databaseURL, 63, "migrations/000063_ai_workflows.down.sql")
}

// WorkflowTool is for callers that have already checked administrator access.
// It never grants execution or exposes the reviewer's private credential status.
func (s *AIStore) WorkflowTool(ctx context.Context, a wf.Scope, id string) (wf.Tool, error) {
	var tool wf.Tool
	err := s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		rows, err := readMCP(ctx, tx, a, id, true, 0)
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].ID != id || rows[0].State != "active" {
			return contract.ErrConflict
		}
		tool = rows[0]
		tool.CredentialVersion = 0
		return nil
	})
	if err != nil {
		return wf.Tool{}, err
	}
	return tool, nil
}

// Pin every tool, including earlier sources of mapped arguments, under the
// registration lock shared with policy, review and credential mutations.
func workflowGrants(ctx context.Context, tx pgx.Tx, a wf.Scope, d wf.Definition, pins map[string]int64, admin bool) (wf.Workflow, []wf.Tool, error) {
	if len(d.Steps) < 1 || len(d.Steps) > 20 || (!admin && !slices.Contains(d.Actors, a.ActorID)) {
		return wf.Workflow{}, nil, contract.ErrConflict
	}
	ids := make([]string, len(d.Steps))
	for i, step := range d.Steps {
		ids[i] = step.ToolID
	}
	tools, err := readMCPByIDs(ctx, tx, a, ids, admin, 0)
	if err != nil {
		return wf.Workflow{}, nil, err
	}
	plan, err := wf.Compile(d, tools)
	if err != nil {
		return wf.Workflow{}, nil, contract.ErrConflict
	}
	if !admin {
		if len(pins) != len(plan.Required) {
			return wf.Workflow{}, nil, contract.ErrConflict
		}
		for _, tool := range tools {
			if tool.CredentialVersion <= 0 || pins[tool.ID] != tool.CredentialVersion {
				return wf.Workflow{}, nil, contract.ErrConflict
			}
		}
	}
	return plan, tools, nil
}

func (s *AIStore) PublishWorkflow(ctx context.Context, a wf.Scope, d wf.Definition) (wf.Revision, error) {
	var rev wf.Revision
	err := s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		plan, _, err := workflowGrants(ctx, tx, a, d, nil, true)
		if err != nil {
			return err
		}
		var last int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version),0) FROM ai_workflows
   WHERE binding_id=$1 AND generation=$2 AND id=$3`, a.BindingID, a.Generation, d.ID).Scan(&last); err != nil {
			return err
		}
		if d.Version != last+1 {
			return contract.ErrConflict
		}
		if _, err := tx.Exec(ctx, `UPDATE ai_workflows SET state='superseded'
   WHERE binding_id=$1 AND generation=$2 AND id=$3 AND state='active'`, a.BindingID, a.Generation, d.ID); err != nil {
			return err
		}
		rev = wf.Revision{Definition: plan.Definition, Reviewer: a.ActorID, State: "active"}
		return tx.QueryRow(ctx, `INSERT INTO ai_workflows(binding_id,generation,id,version,actors,budget,steps,reviewer)
   VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING created_at`, a.BindingID, a.Generation, d.ID, d.Version, d.Actors, d.Budget, d.Steps, a.ActorID).Scan(&rev.CreatedAt)
	})
	if err != nil {
		return wf.Revision{}, err
	}
	return rev, nil
}

func (s *AIStore) DisableWorkflow(ctx context.Context, a wf.Scope, id string, version int64) error {
	return s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		var changed string
		return tx.QueryRow(ctx, `UPDATE ai_workflows SET state='disabled'
   WHERE binding_id=$1 AND generation=$2 AND id=$3 AND version=$4 AND state='active' RETURNING id`, a.BindingID, a.Generation, id, version).Scan(&changed)
	})
}

const workflowColumns = `w.id,w.version,w.actors,w.budget,w.steps,w.reviewer,w.state,w.created_at`

// Filter before pagination, so a revoked or quarantined tool cannot leave an
// apparently usable workflow in the user's list.
const workflowAllowed = `w.state='active' AND $3=ANY(w.actors) AND NOT EXISTS (
  SELECT FROM json_array_elements(w.steps) step WHERE NOT EXISTS (
   SELECT FROM ai_mcp_tools t WHERE t.binding_id=w.binding_id AND t.generation=w.generation
   AND t.id=(step->>'toolId')::uuid AND t.digest=step->>'digest' AND ` + mcpPermission + `))`

func scanWorkflow(row pgx.Row, extra ...any) (wf.Revision, error) {
	var r wf.Revision
	fields := []any{&r.ID, &r.Version, &r.Actors, &r.Budget, &r.Steps, &r.Reviewer, &r.State, &r.CreatedAt}
	err := row.Scan(append(fields, extra...)...)
	return r, err
}

func (s *AIStore) ListWorkflows(ctx context.Context, a wf.Scope, admin bool, offset int) ([]wf.Revision, error) {
	var result []wf.Revision
	err := s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		// Apply visibility before paging. Only the returned revisions need
		// the administrator's next-version lookup across all publications.
		rows, err := tx.Query(ctx, `SELECT `+workflowColumns+`,
   CASE WHEN $4 THEN (SELECT max(v.version)::bigint + 1 FROM ai_workflows v
      WHERE v.binding_id=$1 AND v.generation=$2 AND v.id=w.id) ELSE 0 END
   FROM (SELECT `+workflowColumns+` FROM ai_workflows w
     WHERE w.binding_id=$1 AND w.generation=$2 AND ($4 OR (`+workflowAllowed+`))
     ORDER BY w.created_at DESC,w.id,w.version DESC LIMIT 25 OFFSET $5) w
   ORDER BY w.created_at DESC,w.id,w.version DESC`, a.BindingID, a.Generation, a.ActorID, admin, offset)
		if err != nil {
			return err
		}
		result, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (wf.Revision, error) {
			var next int64
			r, err := scanWorkflow(row, &next)
			r.NextVersion = next
			if !admin {
				r.Actors = nil
				r.Reviewer = ""
			}
			return r, err
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func activeWorkflow(ctx context.Context, tx pgx.Tx, a wf.Scope, id string, version int64) (wf.Revision, error) {
	return scanWorkflow(tx.QueryRow(ctx, `SELECT `+workflowColumns+` FROM ai_workflows w
  WHERE w.binding_id=$1 AND w.generation=$2 AND w.id=$4 AND w.version=$5 AND `+workflowAllowed, a.BindingID, a.Generation, a.ActorID, id, version))
}

func (s *AIStore) GetWorkflow(ctx context.Context, a wf.Scope, id string, version int64) (wf.Revision, error) {
	var r wf.Revision
	err := s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		var err error
		r, err = activeWorkflow(ctx, tx, a, id, version)
		return err
	})
	if err != nil {
		return wf.Revision{}, err
	}
	return r, nil
}

func (s *AIStore) StartWorkflow(ctx context.Context, a wf.Scope, d wf.Definition, pins map[string]int64) (wf.Run, error) {
	var run wf.Run
	err := s.mcpTx(ctx, a, mcpTransfer, func(tx pgx.Tx, _ aiKeyring) error {
		rev, err := activeWorkflow(ctx, tx, a, d.ID, d.Version)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(d, rev.Definition) {
			return contract.ErrConflict
		}
		if _, _, err := workflowGrants(ctx, tx, a, d, pins, false); err != nil {
			return err
		}
		session := sha256.Sum256([]byte(a.SessionID))
		run = wf.Run{ID: uuid.NewString(), WorkflowID: d.ID, Version: d.Version, State: "ready", Epoch: 1, Budget: d.Budget, Credentials: maps.Clone(pins), Results: []wf.Result{}}
		return tx.QueryRow(ctx, `INSERT INTO ai_workflow_runs(id,binding_id,generation,workflow_id,version,cluster_id,actor_id,session_hash,policy_revision,credentials)
   VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING created_at,expires_at`,
			run.ID, a.BindingID, a.Generation, d.ID, d.Version, a.ClusterID, a.ActorID, session[:], a.PolicyRev, pins).Scan(&run.CreatedAt, &run.ExpiresAt)
	})
	if err != nil {
		return wf.Run{}, err
	}
	return run, nil
}

const workflowRunColumns = `r.id::text,r.workflow_id,r.version,r.next_step,r.spent,w.budget,r.created_at,r.expires_at,r.epoch,w.steps`
const workflowDefinitionJoin = ` JOIN ai_workflows w ON
 (r.binding_id,r.generation,r.workflow_id,r.version)=(w.binding_id,w.generation,w.id,w.version)`
const workflowRunScope = ` WHERE r.binding_id=$1 AND r.generation=$2 AND r.cluster_id=$3 AND r.actor_id=$4 AND r.session_hash=$5`
const workflowOwner = ` FROM ai_workflow_runs r` + workflowDefinitionJoin + workflowRunScope

func scanWorkflowRun(row pgx.Row, extra ...any) (wf.Run, []wf.Step, error) {
	var r wf.Run
	var steps []wf.Step
	fields := []any{&r.ID, &r.WorkflowID, &r.Version, &r.Next, &r.Spent, &r.Budget, &r.CreatedAt, &r.ExpiresAt, &r.Epoch, &steps, &r.State}
	if err := row.Scan(append(fields, extra...)...); err != nil {
		return wf.Run{}, nil, err
	}
	if r.Next > len(steps) {
		return wf.Run{}, nil, contract.ErrConflict
	}
	r.Results = make([]wf.Result, r.Next)
	for i, step := range steps[:r.Next] {
		r.Results[i] = wf.Result{Step: step.ID, ToolID: step.ToolID, Digest: step.Digest}
	}
	return r, steps, nil
}

// History deliberately never selects ciphertext or credential versions.
// Results contain only the completed prefix of the pinned revision.
func (s *AIStore) WorkflowHistory(ctx context.Context, a wf.Scope, offset int) ([]wf.Run, error) {
	var runs []wf.Run
	err := s.mcpTx(ctx, a, mcpRegistry, func(tx pgx.Tx, _ aiKeyring) error {
		session := sha256.Sum256([]byte(a.SessionID))
		// Each run references exactly one definition by foreign key. Page
		// scoped metadata first so skipped runs never load definition steps.
		rows, err := tx.Query(ctx, `SELECT `+workflowRunColumns+`,
   CASE WHEN r.state='running' AND r.lease_until<=statement_timestamp() THEN 'failed'
    WHEN r.state IN ('ready','paused') AND r.expires_at<=statement_timestamp() THEN 'expired'
    ELSE r.state END
    FROM (SELECT r.id,r.binding_id,r.generation,r.workflow_id,r.version,r.next_step,r.spent,
                 r.created_at,r.expires_at,r.epoch,r.state,r.lease_until
          FROM ai_workflow_runs r`+workflowRunScope+` AND r.created_at>statement_timestamp()-interval '30 days'
          ORDER BY r.created_at DESC,r.id LIMIT 25 OFFSET $6) r`+workflowDefinitionJoin+`
    ORDER BY r.created_at DESC,r.id`, a.BindingID, a.Generation, a.ClusterID, a.ActorID, session[:], offset)
		if err != nil {
			return err
		}
		runs, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (wf.Run, error) {
			run, _, err := scanWorkflowRun(row)
			return run, err
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	return runs, nil
}

// Keep a single envelope for the bounded prefix (20 outputs of at most 4 KiB).
// The prefix length changes on every successful step. Control operations never
// change its binding, and cannot splice outputs across sessions or runs.
func workflowBinding(a wf.Scope, session []byte, r wf.Run) RecordBinding {
	row := strings.Join([]string{a.BindingID, a.Generation, a.ClusterID, hex.EncodeToString(session), strconv.FormatInt(a.PolicyRev, 10), r.ID, r.WorkflowID, strconv.FormatInt(r.Version, 10), strconv.FormatInt(r.ExpiresAt.UnixMicro(), 10)}, "\x00")
	return RecordBinding{a.ActorID, row, "ai_workflow_runs", int64(r.Next)}
}

type workflowRecord struct {
	wf.Run
	plan  wf.Workflow
	tools []wf.Tool
}

// Retrieve a locked snapshot. Protective transitions need only the owner
// and registration. All other actions require the original authority in full.
func (s *AIStore) lockedWorkflow(ctx context.Context, tx pgx.Tx, a wf.Scope, id string, protective, outputs bool) (workflowRecord, error) {
	session := sha256.Sum256([]byte(a.SessionID))
	var d wf.Definition
	var active, live bool
	var pins map[string]int64
	var ciphertext []byte
	var key int
	run, steps, err := scanWorkflowRun(tx.QueryRow(ctx, `SELECT `+workflowRunColumns+`,r.state,w.actors,
   w.state='active' AND r.policy_revision=$7,coalesce(r.lease_until>clock_timestamp(),true),r.credentials,
   CASE WHEN $8 THEN r.ciphertext END,coalesce(r.key_version,0)`+workflowOwner+`
   AND r.id=$6 AND r.expires_at>clock_timestamp() FOR UPDATE OF r`,
		a.BindingID, a.Generation, a.ClusterID, a.ActorID, session[:], id, a.PolicyRev, outputs), &d.Actors, &active, &live, &pins, &ciphertext, &key)
	if err != nil {
		return workflowRecord{}, err
	}
	rec := workflowRecord{Run: run}
	if protective {
		return rec, nil
	}
	if !active || !live || run.State == "failed" || run.State == "cancelled" || run.State == "expired" {
		return workflowRecord{}, contract.ErrConflict
	}
	rec.Credentials = pins
	d.ID, d.Version, d.Steps, d.Budget = run.WorkflowID, run.Version, steps, run.Budget
	rec.plan, rec.tools, err = workflowGrants(ctx, tx, a, d, pins, false)
	if err != nil {
		return workflowRecord{}, err
	}
	if outputs && run.Next > 0 {
		raw, err := s.Open(workflowBinding(a, session[:], run), ciphertext, key)
		if err != nil {
			return workflowRecord{}, err
		}
		defer clear(raw)
		var saved []json.RawMessage
		if json.Unmarshal(raw, &saved) != nil || len(saved) != run.Next {
			return workflowRecord{}, errAIRecord
		}
		for i, b := range saved {
			rec.Results[i].Output = b
		}
	}
	return rec, nil
}

func (s *AIStore) WorkflowRun(ctx context.Context, a wf.Scope, id string) (wf.Run, error) {
	var rec workflowRecord
	err := s.mcpTx(ctx, a, mcpTransfer, func(tx pgx.Tx, _ aiKeyring) error {
		var err error
		rec, err = s.lockedWorkflow(ctx, tx, a, id, false, true)
		if err != nil {
			return err
		}
		// A row lock wait or a slow key mount can outlive the deadline
		// evaluated by the initial SELECT.
		var live bool
		return tx.QueryRow(ctx, `SELECT true FROM ai_workflow_runs
			WHERE id=$1 AND expires_at>clock_timestamp() AND (lease_until IS NULL OR lease_until>clock_timestamp())`, id).Scan(&live)
	})
	if err != nil {
		return wf.Run{}, err
	}
	return rec.Run, nil
}

func (s *AIStore) ControlWorkflow(ctx context.Context, a wf.Scope, id, action string, epoch int64) (wf.Run, error) {
	mode := mcpRegistry
	if action == "resume" {
		mode = mcpTransfer
	}
	var run wf.Run
	err := s.mcpTx(ctx, a, mode, func(tx pgx.Tx, _ aiKeyring) error {
		rec, err := s.lockedWorkflow(ctx, tx, a, id, action != "resume", false)
		if err != nil {
			return err
		}
		if rec.Epoch != epoch {
			return contract.ErrConflict
		}
		run = rec.Run
		switch {
		case action == "pause" && (run.State == "ready" || run.State == "running"):
			run.State = "paused"
		case action == "resume" && run.State == "paused":
			run.State = "ready"
		case action == "cancel" && (run.State == "ready" || run.State == "running" || run.State == "paused"):
			run.State = "cancelled"
		default:
			return contract.ErrConflict
		}
		return tx.QueryRow(ctx, `UPDATE ai_workflow_runs SET state=$3,epoch=epoch+1,lease_until=NULL,
    ciphertext=CASE WHEN $3='cancelled' THEN NULL ELSE ciphertext END,
    key_version=CASE WHEN $3='cancelled' THEN NULL ELSE key_version END
    WHERE id=$1 AND epoch=$2 AND expires_at>clock_timestamp()
    AND (lease_until IS NULL OR lease_until>clock_timestamp() OR $3='cancelled') RETURNING epoch`, id, epoch, run.State).Scan(&run.Epoch)
	})
	if err != nil {
		return wf.Run{}, err
	}
	return run, nil
}

func (rec workflowRecord) matches(r wf.Run, state string) bool {
	return rec.ID == r.ID && rec.State == state && r.State == state && rec.WorkflowID == r.WorkflowID && rec.Version == r.Version && rec.Epoch == r.Epoch && rec.Next == r.Next && rec.Spent == r.Spent && rec.Budget == r.Budget
}

// Only an exact ready snapshot may consume a slot. Each attempt debits its
// full timeout before any call, including interrupted or cancelled attempts.
func (s *AIStore) ClaimWorkflow(ctx context.Context, a wf.Scope, r wf.Run) (wf.Run, error) {
	var run wf.Run
	err := s.mcpTx(ctx, a, mcpTransfer, func(tx pgx.Tx, _ aiKeyring) error {
		rec, err := s.lockedWorkflow(ctx, tx, a, r.ID, false, true)
		if err != nil {
			return err
		}
		if !rec.matches(r, "ready") || !maps.Equal(r.Credentials, rec.Credentials) {
			return contract.ErrConflict
		}
		step, _, err := wf.Prepare(rec.plan, rec.tools, rec.Run)
		if err != nil {
			return contract.ErrConflict
		}
		run = rec.Run
		return tx.QueryRow(ctx, `UPDATE ai_workflow_runs SET state='running',epoch=epoch+1,spent=spent+$3,
    lease_until=least(expires_at,clock_timestamp()+make_interval(secs=>$3::integer))
    WHERE id=$1 AND epoch=$2 AND state='ready' AND expires_at>clock_timestamp()
    RETURNING state,epoch,spent`, r.ID, r.Epoch, step.Timeout).Scan(&run.State, &run.Epoch, &run.Spent)
	})
	if err != nil {
		return wf.Run{}, err
	}
	return run, nil
}

func (s *AIStore) CheckWorkflow(ctx context.Context, a wf.Scope, r wf.Run) error {
	return s.mcpTx(ctx, a, mcpTransfer, func(tx pgx.Tx, _ aiKeyring) error {
		rec, err := s.lockedWorkflow(ctx, tx, a, r.ID, false, false)
		if err != nil {
			return err
		}
		if !rec.matches(r, "running") || !maps.Equal(r.Credentials, rec.Credentials) {
			return contract.ErrConflict
		}
		var live bool
		return tx.QueryRow(ctx, `SELECT true FROM ai_workflow_runs WHERE id=$1 AND lease_until>clock_timestamp()`, r.ID).Scan(&live)
	})
}

func (s *AIStore) FinishWorkflow(ctx context.Context, a wf.Scope, r wf.Run, result *wf.Result) (wf.Run, error) {
	mode := mcpSealTransfer
	if result == nil {
		mode = mcpRegistry
	}
	var run wf.Run
	err := s.mcpTx(ctx, a, mode, func(tx pgx.Tx, ring aiKeyring) error {
		rec, err := s.lockedWorkflow(ctx, tx, a, r.ID, result == nil, result != nil)
		if err != nil {
			return err
		}
		if !rec.matches(r, "running") {
			return contract.ErrConflict
		}
		run = rec.Run
		run.State = "failed"
		var sealed []byte
		var key int
		if result != nil {
			if !maps.Equal(r.Credentials, rec.Credentials) || rec.Next >= len(rec.plan.Steps) {
				return contract.ErrConflict
			}
			// Validate against the original ready snapshot without refunding the debit.
			before := rec.Run
			before.State = "ready"
			before.Spent -= rec.plan.Steps[rec.Next].Timeout
			before.Epoch--
			if err := wf.ValidateResult(rec.plan, rec.tools, before, *result); err != nil {
				return contract.ErrConflict
			}
			run.Results = append(run.Results, *result)
			run.Next++
			run.State = "ready"
			if run.Next == len(rec.plan.Steps) {
				run.State = "completed"
			}
			saved := make([]json.RawMessage, run.Next)
			for i, out := range run.Results {
				saved[i] = out.Output
			}
			raw, err := json.Marshal(saved)
			if err != nil {
				return err
			}
			session := sha256.Sum256([]byte(a.SessionID))
			sealed, key, err = ring.seal(workflowBinding(a, session[:], run), raw)
			clear(raw)
			if err != nil {
				return err
			}
		}
		return tx.QueryRow(ctx, `UPDATE ai_workflow_runs SET state=$3,epoch=epoch+1,next_step=$4,lease_until=NULL,ciphertext=$5,key_version=nullif($6,0)
   WHERE id=$1 AND epoch=$2 AND state='running' AND expires_at>clock_timestamp()
   AND ($3='failed' OR lease_until>clock_timestamp()) RETURNING epoch`, run.ID, r.Epoch, run.State, run.Next, sealed, key).Scan(&run.Epoch)
	})
	if err != nil {
		return wf.Run{}, err
	}
	return run, nil
}

// PurgeWorkflows never waits for in-flight writes and does not require keys.
// Reader deadlines are enforced independently even if a sweep falls behind.
func (s *AIStore) PurgeWorkflows(ctx context.Context) error {
	return s.queueTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE ai_workflow_runs SET ciphertext=NULL,key_version=NULL,lease_until=NULL,
    state=CASE WHEN state='running' THEN 'failed' WHEN state IN ('ready','paused') THEN 'expired' ELSE state END
    WHERE id IN (SELECT id FROM ai_workflow_runs WHERE
     (expires_at<=statement_timestamp() AND (ciphertext IS NOT NULL OR state IN ('ready','paused','running')))
     OR (state='running' AND lease_until<=statement_timestamp())
     ORDER BY expires_at LIMIT 256 FOR UPDATE SKIP LOCKED)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM ai_workflow_runs WHERE id IN (
    SELECT id FROM ai_workflow_runs WHERE created_at<=statement_timestamp()-interval '30 days'
    ORDER BY created_at LIMIT 256 FOR UPDATE SKIP LOCKED)`)
		return err
	})
}

func rewrapWorkflowResults(ctx context.Context, tx pgx.Tx, ring aiKeyring, limit int) (int, error) {
	rows, err := tx.Query(ctx, `SELECT binding_id::text,generation,cluster_id,actor_id,session_hash,policy_revision,
  id::text,workflow_id,version,next_step,expires_at,key_version,ciphertext FROM ai_workflow_runs
  WHERE key_version<$1 AND expires_at>statement_timestamp() ORDER BY key_version,id LIMIT $2 FOR UPDATE`, ring.Active, limit)
	if err != nil {
		return 0, err
	}
	type entry struct {
		a                   wf.Scope
		run                 wf.Run
		session, ciphertext []byte
		key                 int
	}
	batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entry, error) {
		var e entry
		err := row.Scan(&e.a.BindingID, &e.a.Generation, &e.a.ClusterID, &e.a.ActorID, &e.session, &e.a.PolicyRev,
			&e.run.ID, &e.run.WorkflowID, &e.run.Version, &e.run.Next, &e.run.ExpiresAt, &e.key, &e.ciphertext)
		return e, err
	})
	if err != nil {
		return 0, err
	}
	for _, e := range batch {
		b := workflowBinding(e.a, e.session, e.run)
		raw, err := Decrypt(e.ciphertext, ring.Keys[e.key])
		if err != nil {
			return 0, errAIRecord
		}
		payload, err := unpackAIRecord(b, raw, e.key)
		clear(raw)
		if err != nil {
			return 0, err
		}
		sealed, key, err := ring.seal(b, payload)
		clear(payload)
		if err != nil {
			return 0, err
		}
		tag, err := tx.Exec(ctx, `UPDATE ai_workflow_runs SET ciphertext=$1,key_version=$2 WHERE id=$3 AND key_version=$4`, sealed, key, e.run.ID, e.key)
		if err != nil {
			return 0, err
		}
		if tag.RowsAffected() != 1 {
			return 0, contract.ErrConflict
		}
	}
	return len(batch), nil
}
