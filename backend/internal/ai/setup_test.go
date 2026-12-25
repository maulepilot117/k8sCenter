package ai

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestSetupWorkerPools(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
		for _, pool := range []string{"interactive", "shared"} {
			wantClaim(t, s, pool, "interactive")
			last := time.Now()
			if !s.Pressure().LastInteractiveWorkerAt.Equal(last) {
				t.Fatalf("missing %s worker", pool)
			}
			time.Sleep(2 * time.Minute)
			wantClaim(t, s, "background", "")
			got := s.Pressure()
			if !got.LastWorkerAt.Equal(time.Now()) || !got.LastInteractiveWorkerAt.Equal(last) {
				t.Fatalf("background masked stale interactive worker: %+v", got)
			}
		}
	})
}

func TestSetupPickerReadBudget(t *testing.T) {
	grant := contract.ExportGrant{ID: "selected", Rules: []contract.Policy{{Effect: "allow", ActorIDs: []string{"alice"}, Targets: make([]string, 32)}}}
	for _, id := range []string{"first", "second", "third", "fourth", "fifth"} {
		grant.Assignments = append(grant.Assignments, contract.Assignment{ID: id})
	}
	p := contract.PolicySet{Grants: []contract.ExportGrant{grant}}
	q := contract.Scope{ActorID: "alice", AssignmentID: "fourth"}
	if !InPersonalCatalog(p, q, grant.ID) {
		t.Fatal("last visible assignment was blocked")
	}
	q.AssignmentID = "fifth"
	if InPersonalCatalog(p, q, grant.ID) {
		t.Fatal("ready despite omission at the 128-read limit")
	}
	p.Grants[0].Rules[0].Targets = make([]string, 1)
	if !InPersonalCatalog(p, q, grant.ID) {
		t.Fatal("visible assignment was blocked")
	}
}
