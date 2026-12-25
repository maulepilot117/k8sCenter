package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIMonitorConsent(t *testing.T) {
	testMonitorConsent(t, true)
}

func TestAIMonitorUnattendedAudit(t *testing.T) {
	testMonitorConsent(t, false)
}

func testMonitorConsent(t *testing.T, reviewed bool) {
	ctx := t.Context()
	s, interactive, a := consentFixture(t)
	c := &a.Consent
	c.Purpose, c.Strict, c.ID = "monitor", true, interactive.JobID
	if err := s.SaveConsent(ctx, *c); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("monitor consent on interactive job: %v", err)
	}
	if err := s.Finish(ctx, interactive, "failed"); err != nil {
		t.Fatal(err)
	}
	m := contract.Monitor{ID: uuid.NewString(), OwnerID: c.Scope.ActorID, ClusterID: c.Scope.ClusterID, State: "active", Revision: 1,
		Config: contract.MonitorConfig{IdentityID: uuid.NewString(), Unattended: !reviewed}}
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	r := contract.MonitorRun{MonitorID: m.ID, JobID: uuid.NewString(), Revision: 1, Held: reviewed, Source: "alert",
		EventID: uuid.NewString(), ObservedAt: time.Now(), ExpiresAt: c.ExpiresAt, Scope: c.Scope, Prompt: "monitor"}
	if _, err := s.AdmitMonitor(ctx, r, 0); err != nil {
		t.Fatal(err)
	}
	c.ID, c.JobID = r.JobID, r.JobID
	if reviewed {
		if err := s.SaveConsent(ctx, *c); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatalf("held before review: %v", err)
		}
		if err := s.ReviewMonitor(ctx, m.ID, r.JobID, m.Revision); err != nil {
			t.Fatal(err)
		}
	}
	l, err := s.Claim(ctx, "worker", "shared")
	if err != nil || l.JobID != r.JobID {
		t.Fatalf("claim monitor job: %v", err)
	}
	for _, purpose := range []string{"probe", "investigation"} {
		wrong := *c
		wrong.Purpose = purpose
		if err := s.SaveConsent(ctx, wrong); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatalf("%s consent on background job: %v", purpose, err)
		}
	}
	c.Strict = false
	if err := s.SaveConsent(ctx, *c); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("reusable approval: %v", err)
	}
	c.Strict = true
	if err := s.SaveConsent(ctx, *c); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrBudgetExceeded) {
		t.Fatalf("missing budget: %v", err)
	}
	if err := s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: m.OwnerID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 10, Bytes: 9999, Tokens: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckDispatch(ctx, l, a); err != nil {
		t.Fatal(err)
	}
	if err := s.CompleteMonitor(ctx, l, "uncertain", ""); !errors.Is(err, contract.ErrLeaseLost) {
		t.Fatalf("closed unsettled attempt: %v", err)
	}
	if err := s.EndDispatch(ctx, l, a, a.Maximum, "success"); err != nil {
		t.Fatal(err)
	}
	a.AttemptID = uuid.NewString()
	if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrConsentRequired) {
		t.Fatalf("second egress: %v", err)
	}
	events, err := s.ListAudit(ctx, contract.AuditFilter{OperationID: r.JobID})
	if err != nil || len(events) != 2 {
		t.Fatalf("expected one audited attempt and outcome, got %d: %v", len(events), err)
	}
	wantApprover := ""
	if reviewed {
		wantApprover = m.OwnerID
	}
	for _, event := range events {
		if event.OperationID != r.JobID || event.ActorID != m.OwnerID || event.ApproverID != wantApprover {
			t.Fatalf("incorrect monitor %s attribution (reviewed=%t)", event.Phase, reviewed)
		}
	}
	m.State, m.Revision = "disabled", 2
	if err := s.PutMonitor(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginDispatch(ctx, l, a); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("disabled monitor: %v", err)
	}
}
