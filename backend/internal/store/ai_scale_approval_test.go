package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func simpleScaleFixture(t *testing.T) (*AIStore, contract.ModelAccess, contract.Plan) {
	t.Helper()
	s, a, j, _ := readAdmissionFixture(t)
	a.DataScope = contract.ModelSummaries
	a, err := s.SaveModelAccess(t.Context(), &auth.User{ID: a.OwnerID, Roles: []string{"admin"}}, "local", a)
	if err != nil {
		t.Fatal(err)
	}
	q, _ := contract.ReadSelectors("investigate", "apps/v1/deployments/apps/web/uid")
	q.ActorID, q.SessionID, q.ReadPrincipal = j.Scope.ActorID, j.Scope.SessionID, j.Scope.ReadPrincipal
	q.ClusterID, q.BindingID, q.Generation, q.PolicyRev = a.ClusterID, a.BindingID, a.Generation, a.PolicyRev
	q.AccessID, q.AccessRev, q.RouteID, q.RouteRev, q.Model = a.ID, a.Revision, a.RouteID, a.RouteRev, a.Model
	q.InvestigationID, q.AgentPin, q.ExpiresAt = j.Scope.InvestigationID, uuid.NewString(), j.Scope.ExpiresAt
	now := time.Now().UTC().Truncate(time.Microsecond)
	p := contract.Plan{ID: uuid.NewString(), OperationID: uuid.NewString(), Initiator: q.ActorID, Scope: q, Revision: 1,
		ConversationJobID: j.ID, ConversationRevision: 1, ScaleLevel: 3, ApprovalEligible: true, CreatedAt: now, ExpiresAt: now.Add(time.Minute),
		Items: []contract.PlanItem{{OperationID: uuid.NewString(), Verb: "scale", Target: "apps/v1/deployments/apps/web", UID: "uid", ResourceVersion: "42",
			Ownership: "unmanaged", Scale: &contract.ScaleChange{Current: 1, Desired: 2}, Request: []byte(`{"replicas":2}`), DryRun: []byte(`{"replicas":2}`), Diff: []byte(`{"spec":{"replicas":2}}`)}}}
	p.Digest, err = contract.ScaleDigest(p)
	if err != nil {
		t.Fatal("simple scale digest", err)
	}
	p, err = s.SavePlan(t.Context(), p)
	if err != nil {
		t.Fatal("simple scale preview", err)
	}
	return s, a, p
}

func TestScaleApprovalStore(t *testing.T) {
	ctx := t.Context()
	s, _, p := simpleScaleFixture(t)
	ctx = auth.ContextWithUser(ctx, &auth.User{ID: p.Initiator, SessionID: p.Scope.SessionID})
	got, err := s.ApprovalPlan(ctx, p.Initiator, "local", p.ID, p.Digest)
	if err != nil {
		t.Fatal(err)
	}
	changed := got
	changed.Scope.SessionID = uuid.NewString()
	if err := s.ConsumeApproval(ctx, changed, uuid.New()); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("other session: %v", err)
	}
	ids := []uuid.UUID{uuid.New(), uuid.New()}
	results := make(chan error, 2)
	for _, id := range ids {
		go func() { results <- s.ConsumeApproval(ctx, got, id) }()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, contract.ErrConflict) {
		t.Fatalf("duplicate claims: %v / %v", a, b)
	}
	if _, err := s.ApprovalPlan(ctx, p.Initiator, "local", p.ID, p.Digest); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("consumed plan: %v", err)
	}
}

func TestScaleApprovalRevokedModel(t *testing.T) {
	ctx := t.Context()
	s, a, p := simpleScaleFixture(t)
	ctx = auth.ContextWithUser(ctx, &auth.User{ID: p.Initiator, SessionID: p.Scope.SessionID})
	a.Audience = []string{"other"}
	if _, err := s.SaveModelAccess(ctx, &auth.User{ID: a.OwnerID, Roles: []string{"admin"}}, "local", a); err != nil {
		t.Fatal(err)
	}
	if err := s.ConsumeApproval(ctx, p, uuid.New()); !errors.Is(err, contract.ErrDispatchDenied) && !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("revoked model: %v", err)
	}
	if _, err := s.ApprovalPlan(ctx, p.Initiator, "local", p.ID, p.Digest); err != nil {
		t.Fatalf("denial consumed approval: %v", err)
	}
}

func TestScaleApprovalGovernedReceipt(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	ctx = auth.ContextWithUser(ctx, &auth.User{ID: p.Initiator, SessionID: p.Scope.SessionID})
	p.ID, p.OperationID, p.ConversationJobID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	p.ConversationRevision, p.ScaleLevel = 1, 3
	p.Scope.InvestigationID = uuid.NewString()
	p.Scope.ContextTarget = "apps/v1/deployments/apps/web/uid"
	p.Scope.Targets = []string{p.Scope.ContextTarget}
	p.Items = []contract.PlanItem{{OperationID: uuid.NewString(), Verb: "scale", Target: "apps/v1/deployments/apps/web", UID: "uid", ResourceVersion: "42",
		Ownership: "unmanaged", Scale: &contract.ScaleChange{Current: 1, Desired: 2}, Request: []byte(`{"replicas":2}`), DryRun: []byte(`{"replicas":2}`), Diff: []byte(`{"spec":{"replicas":2}}`)}}
	p.ExpiresAt = time.Now().UTC().Add(time.Second)
	var err error
	p.Digest, err = contract.ScaleDigest(p)
	if err != nil {
		t.Fatal(err)
	}
	p, err = s.SavePlan(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	if err := s.ConsumeApproval(ctx, p, id); err != nil {
		t.Fatal(err)
	}
	item := contract.OperationItem{OperationID: p.Items[0].OperationID, Status: "running"}
	if err := s.SetApprovalItem(ctx, id, item); err != nil {
		t.Fatal(err)
	}
	receipts := NewChangeReceiptStore(s.db.Pool)
	scale := newReceipt(p.Initiator)
	scale.ID = uuid.MustParse(item.OperationID)
	mustInsertReceipt(t, receipts, scale)
	ordinary := mustInsertReceipt(t, receipts, newReceipt(p.Initiator))
	filter := ReceiptQueryParams{OwnerID: p.Initiator, ClusterID: scale.ClusterID}
	checkIsolation := func() {
		t.Helper()
		if got, err := receipts.Get(ctx, scale.ID); err != nil || got == nil || got.ID != scale.ID {
			t.Errorf("approver cannot read scale receipt: %v", err)
		}
		if rows, total, err := receipts.ListForOwner(ctx, filter); err != nil || total != 2 || len(rows) != 2 {
			t.Errorf("approver list: rows=%d total=%d err=%v", len(rows), total, err)
		}
		other := auth.ContextWithUser(t.Context(), &auth.User{ID: p.Initiator, SessionID: uuid.NewString()})
		admin := auth.ContextWithUser(t.Context(), &auth.User{ID: "other", SessionID: p.Scope.SessionID, Roles: []string{"admin"}})
		for _, unauthorized := range []context.Context{t.Context(), other, admin} {
			if got, err := receipts.Get(unauthorized, scale.ID); err != nil || got != nil {
				t.Errorf("scale receipt visibility: found=%t err=%v", got != nil, err)
			}
			if rows, total, err := receipts.ListForOwner(unauthorized, filter); err != nil || total != 1 || len(rows) != 1 || rows[0].ID != ordinary.ID {
				t.Errorf("filtered list: rows=%d total=%d err=%v", len(rows), total, err)
			}
			if got, err := s.ApprovalOperation(unauthorized, p.Initiator, "local", id.String()); !errors.Is(err, contract.ErrConflict) || got.ID != "" || len(got.Items) > 0 {
				t.Errorf("receipt exposed across sessions: %+v %v", got, err)
			}
		}
	}
	checkIsolation()
	item.Status, item.ReceiptID, item.UID = "succeeded", item.OperationID, p.Items[0].UID
	if err := s.SetApprovalItem(ctx, id, item); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(p.ExpiresAt) + 50*time.Millisecond)
	if err := s.PurgePlans(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApprovalPlan(ctx, p.Initiator, "local", p.ID, ""); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("expired snapshot: %v", err)
	}
	checkIsolation()
	op, err := s.ApprovalOperation(ctx, p.Initiator, "local", id.String())
	if err != nil || op.PlanID != p.ID || len(op.Items) != 1 || op.Items[0] != item {
		t.Fatalf("receipt: %+v, %v", op, err)
	}
	url := withDatabase(t, migrationTestBaseURL(t), s.db.Pool.Config().ConnConfig.Database)
	if err := RollbackAIScaleApprovalMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("rollback removed scale receipt protection")
	}
	if _, err := s.ApprovalOperation(ctx, p.Initiator, "local", id.String()); err != nil {
		t.Fatal(err)
	}
	checkIsolation()
}

func TestScaleApprovalFilterPreservesLegacyReceipts(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	if err := s.ConsumeApproval(ctx, p, uuid.New()); err != nil {
		t.Fatal(err)
	}
	receipts := NewChangeReceiptStore(s.db.Pool)
	r := newReceipt(p.Initiator)
	r.ID = uuid.MustParse(p.Items[0].OperationID)
	mustInsertReceipt(t, receipts, r)
	if got, err := receipts.Get(ctx, r.ID); err != nil || got == nil || got.ID != r.ID {
		t.Fatalf("legacy receipt: %v", err)
	}
	rows, total, err := receipts.ListForOwner(ctx, ReceiptQueryParams{OwnerID: p.Initiator})
	if err != nil || total != 1 || len(rows) != 1 || rows[0].ID != r.ID {
		t.Fatalf("legacy list: rows=%d total=%d err=%v", len(rows), total, err)
	}
}

func TestScaleApprovalPolicyChange(t *testing.T) {
	ctx := t.Context()
	s, _, p := simpleScaleFixture(t)
	ctx = auth.ContextWithUser(ctx, &auth.User{ID: p.Initiator, SessionID: p.Scope.SessionID})
	policy, err := s.Policies(ctx, "local")
	if err != nil {
		t.Fatal(err)
	}
	policy.Grants = []contract.ExportGrant{{ID: uuid.NewString(), AgentID: "deployment", AgentRev: 1, RouteID: p.Scope.RouteID, RouteRev: p.Scope.RouteRev, Model: p.Scope.Model, Rules: []contract.Policy{{Effect: "allow", ExpiresAt: p.Scope.ExpiresAt}}}}
	if err := s.PutPolicies(ctx, "admin", policy); err != nil {
		t.Fatal(err)
	}
	if err := s.ConsumeApproval(ctx, p, uuid.New()); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("stale policy: %v", err)
	}
}
