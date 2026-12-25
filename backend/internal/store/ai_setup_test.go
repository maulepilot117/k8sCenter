package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestProbePersistsOnce(t *testing.T) {
	ctx := t.Context()
	s, old, a := consentFixture(t)
	q := a.Consent.Scope
	id := uuid.NewString()
	q.InvestigationID = id
	if _, err := s.ClaimAIProbe(ctx, id, q); !errors.Is(err, contract.ErrQueueFull) {
		t.Fatalf("ignored interactive pool limit: %v", err)
	}
	if err := s.Finish(ctx, old, "completed"); err != nil {
		t.Fatal(err)
	}
	lease, err := s.ClaimAIProbe(ctx, id, q)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimAIProbe(ctx, id, q); !errors.Is(err, contract.ErrConsentRequired) {
		t.Fatalf("replay: %v", err)
	}
	a.Consent.Scope = q
	a.Consent.ID = id
	a.Consent.JobID = id
	a.Consent.Purpose = "probe"
	a.Consent.Strict = true
	if err = s.SaveConsent(ctx, a.Consent); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginDispatch(ctx, lease, a); !errors.Is(err, contract.ErrBudgetExceeded) {
		t.Fatalf("no budget: %v", err)
	}
	if err = s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: q.ActorID, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour), Calls: 1, Bytes: 1024, Tokens: 300}); err != nil {
		t.Fatal(err)
	}
	if err = s.BeginDispatch(ctx, lease, a); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveAIProbe(ctx, lease, a.Consent, 4096, true); err == nil {
		t.Fatal("accepted unfinished probe")
	}
	if err = s.EndDispatch(ctx, lease, a, a.Maximum, "success"); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveAIProbe(ctx, lease, a.Consent, 4096, true); err != nil {
		t.Fatal(err)
	}
	m, err := s.InvestigationModel(ctx, q.RouteID, q.RouteRev, q.Model)
	if err != nil || m.Streaming == nil || !*m.Streaming || m.UsageSupport == nil || !*m.UsageSupport || m.ContextLimit == nil || *m.ContextLimit != 4096 || m.Tools != nil || m.StructuredOutput != nil {
		t.Fatalf("snapshot %+v %v", m, err)
	}
	if err = s.SaveAIProbe(ctx, lease, a.Consent, 8192, true); err == nil {
		t.Fatal("replayed persisted probe")
	}
	if _, err = s.ClaimAIProbe(ctx, id, q); !errors.Is(err, contract.ErrConsentRequired) {
		t.Fatalf("reused completed probe: %v", err)
	}
}
