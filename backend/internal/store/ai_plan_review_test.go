package store

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAIPlanRejection(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	for _, advisory := range []bool{false, true} {
		if advisory {
			p.ID, p.OperationID = uuid.NewString(), uuid.NewString()
			p.Advisory, p.ApprovalEligible = true, false
			for i := range p.Items {
				p.Items[i].OperationID = uuid.NewString()
				p.Items[i].DryRun = nil
			}
			if _, err := s.SavePlan(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		sid := p.Scope.SessionID
		for _, tc := range [][4]string{
			{"other", sid, "local", p.Digest}, {"owner", "other", "local", p.Digest},
			{"owner", sid, "remote", p.Digest}, {"owner", sid, "local", strings.Repeat("b", 64)},
		} {
			if err := s.RejectPlan(ctx, tc[0], tc[1], tc[2], p.ID, tc[3]); !errors.Is(err, contract.ErrConflict) {
				t.Fatalf("foreign rejection: %v", err)
			}
			if tc[3] == p.Digest {
				if got, err := s.ReviewPlan(ctx, tc[0], tc[1], tc[2], p.ID); !errors.Is(err, contract.ErrConflict) || got.ID != "" {
					t.Fatalf("foreign review: %v", err)
				}
			}
		}
		if got, err := s.ReviewPlan(ctx, p.Initiator, sid, "local", p.ID); err != nil || !reflect.DeepEqual(got, p) {
			t.Fatalf("review lost preview: %v", err)
		}
		if advisory {
			if _, err := s.ApprovalPlan(ctx, p.Initiator, "local", p.ID, p.Digest); !errors.Is(err, contract.ErrConflict) {
				t.Fatalf("advisory approval: %v", err)
			}
		}
		if err := s.RejectPlan(ctx, p.Initiator, sid, "local", p.ID, p.Digest); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApprovalPlan(ctx, p.Initiator, "local", p.ID, p.Digest); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("rejected approval: %v", err)
		}
		if err := s.ConsumeApproval(ctx, p, uuid.New()); !errors.Is(err, contract.ErrConflict) {
			t.Fatalf("consumed rejected plan: %v", err)
		}
		if got, err := s.ReviewPlan(ctx, p.Initiator, sid, "local", p.ID); !errors.Is(err, contract.ErrConflict) || got.ID != "" {
			t.Fatalf("rejected review: %v", err)
		}
		if got, err := s.SavePlan(ctx, p); !errors.Is(err, contract.ErrConflict) || got.ID != "" {
			t.Fatalf("rejected retry: %v", err)
		}
		var skipped int
		if err := s.db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_plan_items WHERE plan_id=$1 AND status='skipped'", p.ID).Scan(&skipped); err != nil || skipped != len(p.Items) {
			t.Fatalf("skipped %d: %v", skipped, err)
		}
	}
}

func TestAIConsumedPlanUnavailable(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	if err := s.ConsumeApproval(ctx, p, uuid.New()); err != nil {
		t.Fatal(err)
	}
	// Every item is still pending until the executor starts its first write.
	if err := s.RejectPlan(ctx, p.Initiator, p.Scope.SessionID, "local", p.ID, p.Digest); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("rejected consumed plan: %v", err)
	}
	if got, err := s.ReviewPlan(ctx, p.Initiator, p.Scope.SessionID, "local", p.ID); !errors.Is(err, contract.ErrConflict) || got.ID != "" {
		t.Fatalf("consumed review: %v", err)
	}
	if got, err := s.SavePlan(ctx, p); !errors.Is(err, contract.ErrConflict) || got.ID != "" {
		t.Fatalf("consumed retry: %v", err)
	}
}

func TestAIPlanRejectRace(t *testing.T) {
	ctx := t.Context()
	s, p := approvalFixture(t, time.Minute)
	reject := func() error { return s.RejectPlan(ctx, p.Initiator, p.Scope.SessionID, "local", p.ID, p.Digest) }
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() { <-start; results <- reject() }()
	go func() { <-start; results <- s.ConsumeApproval(ctx, p, uuid.New()) }()
	close(start)
	win, lose := <-results, <-results
	if win != nil {
		win, lose = lose, win
	}
	if win != nil || !errors.Is(lose, contract.ErrConflict) {
		t.Fatalf("consume/reject: %v / %v", win, lose)
	}
	if err := reject(); !errors.Is(err, contract.ErrConflict) {
		t.Fatalf("second rejection: %v", err)
	}
}
