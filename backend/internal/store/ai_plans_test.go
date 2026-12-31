package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAISavePlan(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	a, err := s.Agent(ctx, "deployment", 1)
	if err != nil || a.OwnerID != "system" || a.ActiveRev != 1 || a.State != "published" || a.Config.MaxLevel != 2 {
		t.Fatalf("seed: %+v %v", a, err)
	}
	catalog, err := s.Agents(ctx, "", 10, 0)
	if err != nil || len(catalog) != 8 {
		t.Fatalf("deployment missing from agent catalog: %v", err)
	}
	levels := map[string]int{}
	for _, agent := range catalog {
		levels[agent.ID] = int(agent.Config.MaxLevel)
	}
	if !reflect.DeepEqual(levels, map[string]int{"general": 1, "sre": 1, "deployment": 2, "networking": 1, "storage": 1,
		"security": 1, "compliance": 1, "cost-optimization": 1}) {
		t.Fatalf("unexpected builtin authority: %v", levels)
	}
	if err := NewClusterStore(s.db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"); err != nil {
		t.Fatal(err)
	}
	policy, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	route, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	q := contract.Scope{ActorID: "owner", SessionID: uuid.NewString(), ClusterID: "local", Generation: "local", BindingID: policy.BindingID, PolicyRev: 1,
		AgentID: "deployment", AgentRev: 1, RouteID: route.ID, RouteRev: 1, Model: "review", Namespaces: []string{"apps"}, ExpiresAt: now.Add(time.Hour)}
	g := contract.ExportGrant{ID: uuid.NewString(), AgentID: q.AgentID, AgentRev: 1, RouteID: q.RouteID, RouteRev: 1, Model: q.Model,
		Rules:    []contract.Policy{{Effect: "allow", ExpiresAt: q.ExpiresAt}},
		Workload: &contract.WorkloadConstraints{Namespace: "apps", Deployment: "web", Service: "web", ServiceAccount: "runtime", Images: []string{"private:v1"}, MaxReplicas: 2, MaxCPUMillis: 100, MaxMemoryBytes: 1024, Ports: []int32{80}}}
	policy.Grants = []contract.ExportGrant{g}
	if err = s.PutPolicies(ctx, "admin", policy); err != nil {
		t.Fatal(err)
	}
	saved, err := s.Policies(ctx, "local")
	if err != nil || len(saved.Grants) != 1 || !reflect.DeepEqual(saved.Grants[0].Workload, g.Workload) {
		t.Fatalf("lost workload constraints: %v", err)
	}
	p := contract.Plan{ID: uuid.NewString(), OperationID: uuid.NewString(), Initiator: q.ActorID, GrantID: g.ID, Digest: strings.Repeat("a", 64), Revision: 1,
		Observations: []string{"Verified controller links: 1."},
		Scope:        q, CreatedAt: now, ExpiresAt: now.Add(5 * time.Minute), ApprovalEligible: true, Items: []contract.PlanItem{
			{OperationID: uuid.NewString(), Verb: "create", Target: "deployment/web", ExpectedAbsence: true, Request: []byte(`{"image":"private:v1"}`), DryRun: []byte(`{"uid":"first"}`), Diff: []byte("{}")},
			{OperationID: uuid.NewString(), Verb: "create", Target: "core/v1/services/apps/web", ExpectedAbsence: true, Request: []byte("{}"), DryRun: []byte(`{"spec":{"clusterIP":"10.0.0.1"}}`), Diff: []byte("{}")},
		}}
	// Force a unique violation on the second position, after the
	// header and first item have executed. Neither may commit.
	bad := p
	bad.Items = append([]contract.PlanItem(nil), p.Items...)
	bad.Items[1].OperationID = bad.Items[0].OperationID
	if _, err := s.SavePlan(ctx, bad); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("duplicate operation: %v", err)
	}
	var remaining int
	if err := s.db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ai_plans WHERE id=$1) +
        (SELECT count(*) FROM ai_plan_items WHERE plan_id=$1)`, bad.ID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("partial plan: %d rows, %v", remaining, err)
	}

	type result struct {
		p   contract.Plan
		err error
	}
	ch := make(chan result, 2)
	for range 2 {
		retry := p
		retry.ID = uuid.NewString()
		retry.Items = append([]contract.PlanItem(nil), p.Items...)
		for i := range retry.Items {
			retry.Items[i].OperationID = uuid.NewString()
		}
		go func() { got, err := s.SavePlan(ctx, retry); ch <- result{got, err} }()
	}
	one, two := <-ch, <-ch
	if one.err != nil || two.err != nil || one.p.ID == "" || one.p.ID != two.p.ID || !reflect.DeepEqual(one.p.Items, two.p.Items) {
		t.Fatalf("concurrent retries: %v %v", one.err, two.err)
	}
	var ciphertext []byte
	var ordered []string
	if err := s.db.Pool.QueryRow(ctx, "SELECT array_agg(operation_id::text ORDER BY position) FROM ai_plan_items WHERE plan_id=$1", one.p.ID).Scan(&ordered); err != nil || !reflect.DeepEqual(ordered, []string{one.p.Items[0].OperationID, one.p.Items[1].OperationID}) {
		t.Fatalf("item operations lost or reordered: %v", err)
	}
	p.Items[1].DryRun = []byte(`{"spec":{"clusterIP":"10.0.0.2"}}`)
	if replay, err := s.SavePlan(ctx, p); err != nil || !reflect.DeepEqual(replay.Items, one.p.Items) || string(replay.Items[1].DryRun) != `{"spec":{"clusterIP":"10.0.0.1"}}` {
		t.Fatalf("retry lost original dry-run or operation IDs: %v", err)
	}
	// Even a stale digest must not expose dependency data after a denied read.
	denied := p
	denied.Observations = []string{"Verified controller links: 0. Some reads were denied."}
	if replay, err := s.SavePlan(ctx, denied); !errors.Is(err, contract.ErrConflict) || len(replay.Observations) != 0 {
		t.Fatalf("changed dependency observations returned prior evidence: %v", err)
	}
	var items int
	if err = s.db.Pool.QueryRow(ctx, "SELECT ciphertext,(SELECT count(*) FROM ai_plan_items WHERE plan_id=$1) FROM ai_plans WHERE id=$1", one.p.ID).Scan(&ciphertext, &items); err != nil || items != 2 || bytes.Contains(ciphertext, []byte("private:v1")) {
		t.Fatalf("items=%d encrypted preview: %v", items, err)
	}
	for i, change := range []func(*contract.Plan){
		func(p *contract.Plan) { p.Scope.ActorID = "other"; p.Initiator = "other" },
		func(p *contract.Plan) { p.Scope.SessionID = "other" },
		func(p *contract.Plan) { p.Items[0].OperationID = "" },
		func(p *contract.Plan) { p.Items[0].OperationID = "05dbed61-5d41-1cef-8cbc-a06c25741485" },
		func(p *contract.Plan) { p.Scope.Groups = []string{"new-group"} },
		func(p *contract.Plan) { p.ApprovalEligible = false; p.Advisory = true },
		func(p *contract.Plan) { p.Scope.Namespaces = []string{"other"} },
		func(p *contract.Plan) { p.Digest = strings.Repeat("b", 64) },
		func(p *contract.Plan) { p.Items[0].Request = []byte("{}") },
		func(p *contract.Plan) { p.Items[0].DryRun = []byte("{}") },
		func(p *contract.Plan) { p.OperationID = uuid.NewString(); p.Scope.BindingID = uuid.NewString() },
		func(p *contract.Plan) { p.OperationID = uuid.NewString(); p.Scope.PolicyRev++ },
		func(p *contract.Plan) { p.OperationID = uuid.NewString(); p.GrantID = uuid.NewString() },
		func(p *contract.Plan) { p.OperationID = uuid.NewString(); p.ExpiresAt = now.Add(time.Hour) },
		func(p *contract.Plan) {
			p.OperationID = uuid.NewString()
			p.CreatedAt = now.Add(-6 * time.Minute)
			p.ExpiresAt = now.Add(-time.Minute)
		},
	} {
		other := p
		other.Items = append([]contract.PlanItem(nil), p.Items...)
		change(&other)
		if got, err := s.SavePlan(ctx, other); !errors.Is(err, contract.ErrConflict) || got.ID != "" {
			t.Fatalf("invalid or changed plan %d: %v", i, err)
		}
	}
	expired := uuid.NewString()
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_plans(id,operation_id,owner_id,revision,digest,created_at,expires_at,approval_eligible,ciphertext,key_version)
		SELECT gen_random_uuid(),$1,owner_id,revision,digest,now()-interval '6 minutes',now()-interval '1 minute',false,ciphertext,key_version FROM ai_plans`, expired); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgePlans(ctx); err != nil {
		t.Fatal(err)
	}
	var purged bool
	if err := s.db.Pool.QueryRow(ctx, "SELECT ciphertext IS NULL FROM ai_plans WHERE operation_id=$1", expired).Scan(&purged); err != nil || !purged {
		t.Fatalf("expired content retained: %v", err)
	}
	reused := p
	reused.OperationID = expired
	if _, err := s.SavePlan(ctx, reused); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("recreated expired preview: %v", err)
	}
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	rotated, err := NewAIStoreWithKeyFile(s.db, "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := rotated.RewrapJobs(ctx, 1); err != nil || n != 1 {
		t.Fatalf("rotated %d: %v", n, err)
	}
	replaceAIRing(t, path, ringTwo)
	if got, err := rotated.SavePlan(ctx, p); err != nil || got.ID != one.p.ID || string(got.Items[0].DryRun) != `{"uid":"first"}` {
		t.Fatalf("lost original preview: %v", err)
	}
	// A new publication preserves the pin until disablement changes its epoch.
	a.Revision, a.OperationID, a.PublisherID = 2, uuid.NewString(), "admin"
	if _, err := rotated.SaveAgent(ctx, a, 1, contract.Scope{}); err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.SavePlan(ctx, p); err != nil {
		t.Fatalf("still published pin: %v", err)
	}
	a.Revision, a.OperationID, a.State, a.DisableEpoch = 3, uuid.NewString(), "disabled", 1
	if _, err := rotated.SaveAgent(ctx, a, 2, contract.Scope{}); err != nil {
		t.Fatal(err)
	}
	a.Revision, a.OperationID, a.State = 4, uuid.NewString(), "published"
	if _, err := rotated.SaveAgent(ctx, a, 3, contract.Scope{}); err != nil {
		t.Fatal(err)
	}
	if _, err := rotated.SavePlan(ctx, p); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("revived a disabled pin: %v", err)
	}
}

// Hold both consumers behind a row lock until the database clock has passed
// expiry. A timestamp computed by the SELECT before FOR UPDATE is too early.
func TestAIPlanExpiryAtLock(t *testing.T) {
	s, ctx := aiQueueFixture(t), t.Context()
	p := contract.Plan{ID: uuid.NewString(), OperationID: uuid.NewString(), Initiator: "owner", Revision: 1}
	if _, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_plans(id,operation_id,owner_id,revision,digest,created_at,expires_at,approval_eligible,ciphertext,key_version)
		VALUES($1,$2,'owner',1,decode(repeat('ab',32),'hex'),now(),now()+interval '1 second',true,'opaque',1)`, p.ID, p.OperationID); err != nil {
		t.Fatal(err)
	}
	blocker, err := s.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx)
	if _, err := blocker.Exec(ctx, "SELECT 1 FROM ai_plans FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	approval, replay := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := s.db.Pool.Exec(ctx, `INSERT INTO ai_approvals(plan_id,plan_revision,approver_id,operation_id,digest)
			SELECT id,revision,owner_id,gen_random_uuid(),digest FROM ai_plans`)
		approval <- err
	}()
	go func() {
		replay <- s.queueTx(ctx, func(tx pgx.Tx) error { _, err := s.replayPlan(ctx, tx, p); return err })
	}()
	for {
		var waiting, expired bool
		if _, err := blocker.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
			t.Fatal(err)
		}
		if err := blocker.QueryRow(ctx, `SELECT (SELECT count(DISTINCT pid)>=2 FROM pg_locks
			WHERE NOT granted AND pid IN (SELECT pid FROM pg_stat_activity WHERE datname=current_database())),
			expires_at<=clock_timestamp() FROM ai_plans`).Scan(&waiting, &expired); err != nil {
			t.Fatal(err)
		}
		if expired {
			if !waiting {
				t.Fatal("both consumers must wait on the plan lock")
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-approval; !isPgError(err, "P0001") {
		t.Errorf("approved after expiry: %v", err)
	}
	if err := <-replay; !errors.Is(err, contract.ErrConflict) {
		t.Errorf("read expired ciphertext: %v", err)
	}
}
