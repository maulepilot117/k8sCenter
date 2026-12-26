package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// The overview is a bounded, personal index. Details must be opened through
// their original authorization paths. It contains no evidence or prompts.
type AIOverview struct {
	ActivityLimited bool                  `json:"activityLimited"`
	DroppedMonitors []OverviewJob         `json:"-"`
	ClusterID       string                `json:"clusterId"`
	Generation      string                `json:"generation"`
	Backlog         int                   `json:"backlog"`
	Dropped         int                   `json:"dropped"`
	Jobs            []OverviewJob         `json:"jobs"`
	Approvals       []OverviewApproval    `json:"approvals"`
	Monitors        []OverviewMonitor     `json:"monitors"`
	Findings        []OverviewFinding     `json:"findings"`
	Providers       []ProviderObservation `json:"providers"`
	SubmittedWrites []SubmittedWrite      `json:"submittedWrites"`
	Audit           []OverviewEvent       `json:"audit"`
}
type OverviewJob struct {
	MonitorID string    `json:"-"`
	Revision  int64     `json:"-"`
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Pool      string    `json:"pool"`
	ExpiresAt time.Time `json:"expiresAt"`
}
type OverviewApproval struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	MonitorID string    `json:"monitorId,omitempty"`
	Revision  int64     `json:"revision,omitempty"`
	ExpiresAt time.Time `json:"expiresAt"`
}
type OverviewMonitor struct {
	ID               string                     `json:"id"`
	State            string                     `json:"state"`
	Revision         int64                      `json:"revision"`
	CollectionStatus *contract.CollectionStatus `json:"collectionStatus,omitempty"`
}
type OverviewFinding struct {
	ID         string    `json:"id"`
	MonitorID  string    `json:"monitorId"`
	Revision   int64     `json:"revision"`
	State      string    `json:"state"`
	ObservedAt time.Time `json:"observedAt"`
}
type ProviderObservation struct {
	RouteID    string    `json:"routeId"`
	State      string    `json:"state"`
	ObservedAt time.Time `json:"observedAt"`
}
type SubmittedWrite struct {
	ID          string    `json:"id"`
	PlanID      string    `json:"planId,omitempty"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submittedAt"`
}
type OverviewEvent struct {
	Action  string    `json:"action"`
	Outcome string    `json:"outcome"`
	At      time.Time `json:"at"`
}

func (s *AIStore) FindingMonitor(ctx context.Context, actor, cluster, job string) (string, error) {
	var id string
	err := s.db.Pool.QueryRow(ctx, `SELECT m.id::text FROM ai_monitor_runs r
 JOIN ai_jobs j ON j.id=r.job_id JOIN ai_monitors m ON m.id=r.monitor_id
 WHERE j.id=$1 AND j.owner_id=$2 AND m.owner_id=$2 AND m.cluster_id=$3
 AND m.state='active' AND m.revision=r.revision AND r.ciphertext IS NOT NULL
 AND r.created_at>statement_timestamp()-interval '720 hours'`, job, actor, cluster).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", contract.ErrNoJob
	}
	return id, err
}

func overviewRows[T any](ctx context.Context, tx pgx.Tx, query string, args ...any) ([]T, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

// A running marker is committed before the first Kubernetes write. Report
// uncertain submissions too. The admin response omits actor and plan IDs.
const writeSummary = `SELECT a.operation_id::text, CASE WHEN $1::boolean THEN '' ELSE a.plan_id::text END,
 CASE WHEN bool_or(i.status='uncertain') THEN 'uncertain'
      WHEN bool_or(i.status='running') THEN 'running'
      WHEN bool_or(i.status='diverged') THEN 'diverged'
      WHEN bool_or(i.status='failed') THEN 'failed'
      WHEN bool_or(i.status='pending') THEN 'pending' ELSE 'succeeded' END, a.consumed_at
 FROM ai_approvals a JOIN ai_plan_items i ON i.plan_id=a.plan_id
 WHERE ($1 OR (a.approver_id=$2 AND a.cluster_id=$3 AND a.binding_id::text=$4 AND a.cluster_generation=$5))
 GROUP BY a.id
 HAVING bool_or(i.status IN ('running','uncertain','succeeded','diverged') OR i.receipt_id IS NOT NULL)
 ORDER BY bool_or(i.status IN ('running','uncertain')) DESC,a.consumed_at DESC,a.id LIMIT 50`

func (s *AIStore) SubmittedAIWrites(ctx context.Context) ([]SubmittedWrite, error) {
	rows, err := s.db.Pool.Query(ctx, writeSummary, true, "", "", "", "")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[SubmittedWrite])
}

func (s *AIStore) Overview(ctx context.Context, actor, session, cluster string) (AIOverview, error) {
	out := AIOverview{ClusterID: cluster, Jobs: []OverviewJob{}, Monitors: []OverviewMonitor{}}
	if actor == "" || cluster == "" {
		return AIOverview{}, contract.ErrDispatchDenied
	}
	err := pgx.BeginTxFunc(ctx, s.db.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		p, err := s.registration(ctx, tx, cluster, false)
		if err != nil {
			return err
		}
		out.Generation = p.Generation
		// Join only successful previews recorded for this registration. Never
		// decrypt a set of potentially multi-megabyte manifests to list approvals.
		out.Approvals, err = overviewRows[OverviewApproval](ctx, tx, `SELECT p.id::text,'plan','',0,p.expires_at
 FROM ai_plans p WHERE p.owner_id=$1 AND p.approval_eligible AND p.expires_at>statement_timestamp()
 AND p.ciphertext IS NOT NULL AND NOT EXISTS(SELECT FROM ai_approvals WHERE plan_id=p.id)
 AND NOT EXISTS(SELECT FROM ai_plan_items WHERE plan_id=p.id AND status<>'pending')
 AND EXISTS(SELECT FROM ai_audit_events e WHERE e.operation_id=p.operation_id AND e.actor_id=$1
 AND e.action='plan.preview' AND e.cluster_id=$2 AND e.binding_id=$3 AND e.outcome='success')
 ORDER BY p.created_at DESC LIMIT 20`, actor, cluster, p.BindingID)
		if err != nil {
			return err
		}
		if err = s.overviewJobs(ctx, tx, actor, session, p, &out); err != nil {
			return err
		}
		if err = overviewMonitors(ctx, tx, actor, &out); err != nil {
			return err
		}
		out.SubmittedWrites, err = overviewRows[SubmittedWrite](ctx, tx, writeSummary, false, actor, cluster, p.BindingID, p.Generation)
		if err != nil {
			return err
		}
		out.Audit, err = overviewRows[OverviewEvent](ctx, tx, `SELECT action,outcome,occurred_at FROM ai_audit_events
 WHERE actor_id=$1 AND cluster_id=$2 AND phase='outcome' AND binding_id IN ('',$3)
 ORDER BY occurred_at DESC,id DESC LIMIT 20`, actor, cluster, p.BindingID)
		if err != nil {
			return err
		}
		// A recent observed outcome is not a live probe. A missing signal stays absent.
		out.Providers, err = overviewRows[ProviderObservation](ctx, tx, `SELECT DISTINCT ON (route_id) route_id,outcome,occurred_at
 FROM (SELECT route_id,outcome,occurred_at FROM ai_audit_events WHERE actor_id=$1 AND cluster_id=$2
 AND binding_id=$3 AND route_id<>'' AND phase='outcome' AND action='dispatch' AND outcome<>'denied'
 AND occurred_at>=statement_timestamp()-interval '24 hours' ORDER BY occurred_at DESC,id DESC LIMIT 100) recent
 ORDER BY route_id,occurred_at DESC`, actor, cluster, p.BindingID)
		return err
	})
	if err != nil {
		return AIOverview{}, err
	}
	return out, nil
}

func (s *AIStore) overviewJobs(ctx context.Context, tx pgx.Tx, actor, session string, p contract.PolicySet, out *AIOverview) error {
	// Scope is authenticated inside the encrypted job. Bound both the active
	// list and the sample of recently dropped work, reading one record at a time.
	rows, err := tx.Query(ctx, `WITH candidates AS (
 (SELECT id,CASE WHEN status='waiting' AND pool='interactive' THEN least(deadline,`+waitExpiry+`)
     ELSE deadline END AS expires_at FROM ai_jobs
  WHERE owner_id=$1 AND status IN ('queued','waiting','running') ORDER BY created_at DESC LIMIT 256)
 UNION ALL
 (SELECT id,deadline FROM ai_jobs WHERE owner_id=$1 AND status IN ('expired','canceled')
 AND created_at>=statement_timestamp()-interval '24 hours' ORDER BY created_at DESC LIMIT 100))
 SELECT j.id::text,j.status,j.pool,j.deadline,j.ciphertext,j.key_version,
 coalesce(r.monitor_id::text,''),coalesce(r.revision,0),c.expires_at,c.expires_at>statement_timestamp()
 FROM candidates c JOIN ai_jobs j ON j.id=c.id LEFT JOIN ai_monitor_runs r ON r.job_id=j.id
 LEFT JOIN ai_monitors m ON m.id=r.monitor_id
 WHERE r.job_id IS NULL OR (m.owner_id=j.owner_id AND m.revision=r.revision AND m.state='active'
 AND r.ciphertext IS NOT NULL AND r.created_at>statement_timestamp()-interval '720 hours')
 ORDER BY j.created_at DESC`, actor)
	if err != nil {
		return err
	}
	defer rows.Close()
	var active, dropped int
	for rows.Next() {
		var job OverviewJob
		var c []byte
		var version int
		var mon string
		var rev int64
		var live bool
		var deadline time.Time
		if err := rows.Scan(&job.ID, &job.State, &job.Pool, &deadline, &c, &version, &mon, &rev, &job.ExpiresAt, &live); err != nil {
			return err
		}
		if job.State == "canceled" || job.State == "expired" {
			dropped++
		} else {
			active++
		}
		out.ActivityLimited = active >= 256 || dropped >= 100
		j, err := s.decodeJob(actor, job.ID, job.Pool, deadline, c, version)
		if err != nil {
			return err
		}
		q := j.Scope
		if q.ClusterID != p.ClusterID || q.Generation != p.Generation || q.BindingID != p.BindingID {
			continue
		}
		job.MonitorID, job.Revision = mon, rev
		if job.State == "canceled" || job.State == "expired" || !live {
			out.Dropped++
			if mon != "" {
				out.DroppedMonitors = append(out.DroppedMonitors, job)
			}
			continue
		}
		out.Jobs = append(out.Jobs, job)
		if job.State == "queued" {
			out.Backlog++
		}
		if job.State == "waiting" {
			a := OverviewApproval{ID: job.ID, Kind: "monitor", MonitorID: mon, Revision: rev, ExpiresAt: job.ExpiresAt}
			if mon == "" {
				if session == "" || q.SessionID != session || q.InvestigationID == "" {
					continue
				}
				a.Kind, a.ID = "transfer", q.InvestigationID
			}
			out.Approvals = append(out.Approvals, a)
		}
	}
	return rows.Err()
}

func overviewMonitors(ctx context.Context, tx pgx.Tx, actor string, out *AIOverview) error {
	rows, err := tx.Query(ctx, `SELECT m.id::text,m.state,m.revision,w.next_at,w.window_end,w.result
 FROM ai_monitors m LEFT JOIN ai_monitor_windows w ON w.monitor_id=m.id AND w.revision=m.revision
 WHERE m.owner_id=$1 AND m.cluster_id=$2 ORDER BY m.id LIMIT 256`, actor, out.ClusterID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var m OverviewMonitor
		var next, end *time.Time
		var result *string
		if err := rows.Scan(&m.ID, &m.State, &m.Revision, &next, &end, &result); err != nil {
			return err
		}
		if next != nil && result != nil {
			m.CollectionStatus = &contract.CollectionStatus{NextAt: *next, WindowEnd: end, Result: *result}
		}
		out.Monitors = append(out.Monitors, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	out.Findings, err = overviewRows[OverviewFinding](ctx, tx, `SELECT r.job_id::text,m.id::text,m.revision,j.status,r.created_at
 FROM ai_monitors m JOIN ai_monitor_runs r ON r.monitor_id=m.id AND r.revision=m.revision
 JOIN ai_jobs j ON j.id=r.job_id AND j.owner_id=m.owner_id
 WHERE m.owner_id=$1 AND m.cluster_id=$2 AND m.state='active' AND r.ciphertext IS NOT NULL
 AND r.created_at>statement_timestamp()-interval '720 hours'
 AND (j.status IN ('completed','failed','uncertain') OR (j.status='waiting' AND j.deadline>statement_timestamp()))
 ORDER BY r.created_at DESC,r.job_id LIMIT 20`, actor, out.ClusterID)
	return err
}
