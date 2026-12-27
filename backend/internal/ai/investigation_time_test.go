package ai

import (
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// ExpireInvestigationAtSettlement simulates crossing the active cutoff while
// EndDispatch runs. Only call synchronously from the store under Dispatch's lock.
func ExpireInvestigationAtSettlement(i *Investigations, job string) {
	l := i.job(job).run.limit
	l.duration = time.Nanosecond
}

func TestActiveTimeExcludesReviewButNeverExtendsAuthority(t *testing.T) {
	start := time.Now()
	fence := start.Add(20 * time.Minute)
	l := &runLimit{interactive: true, started: start, deadline: fence, duration: 120 * time.Second}
	r := &investigation{run: &AgentRun{limit: l}, deadline: fence}
	r.h.State = "awaiting_consent"
	preview := start.Add(72 * time.Second)
	r.preview.PreviewedAt = preview
	l.pause(preview)
	l.pause(preview.Add(time.Minute))
	v := InvestigationView{State: r.h.State}
	r.timing(&v)
	if v.PausedSeconds == nil || *v.PausedSeconds != 48 || v.ActiveDeadline != nil || v.ApprovalExpiresAt == nil || !v.ApprovalExpiresAt.Equal(preview.Add(contract.ConsentLifetime)) {
		t.Fatal("invalid approval timing", v)
	}
	if !r.available(start.Add(11*time.Minute)) || r.available(preview.Add(contract.ConsentLifetime)) {
		t.Fatal("approval wait/expiry")
	}
	l.resume(start.Add(11 * time.Minute))
	expected := start.Add(11*time.Minute + 48*time.Second)
	if !l.executionEnd().Equal(expected) || !r.available(expected.Add(-time.Second)) || r.available(expected) {
		t.Fatal("active time reset or charged while parked")
	}
	if r.timeoutReason(expected) != "active_timeout" || r.timeoutReason(preview) != "" {
		t.Fatal("wrong timeout reason")
	}
	l.duration = 0
	r.consent = contract.Consent{ID: "approved", ExpiresAt: expected}
	if r.available(expected) || r.timeoutReason(fence) != "" {
		t.Fatal("expired approval still active or attributed to active time")
	}
	r.consent = contract.Consent{}
	if !l.executionEnd().Equal(fence) || r.available(fence) {
		t.Fatal("uncapped agent escaped absolute authority")
	}
	r.h.State = "complete"
	l.pause(start.Add(time.Minute))
	if r.available(start.Add(17 * time.Minute)) {
		t.Fatal("completed run held a slot indefinitely")
	}
	if narrowerDuration(0, 30) != 30 || narrowerDuration(60, 0) != 60 || narrowerDuration(50, 60) != 50 || narrowerDuration(0, 0) != 0 {
		t.Fatal("handoff broadened active time")
	}
}

func TestAutomaticWorkloadIsNarrow(t *testing.T) {
	const target = "apps/v1/deployments/dev/web/id"
	q := contract.Scope{AssignmentID: "a", Intent: "investigate", Profile: "restricted", ContextTarget: target, Targets: []string{target}, Tools: []string{"dependency-graph"}, Fields: []string{"graph", "output", "prompt", "instructions"}}
	d := contract.Decision{AutoReadWorkload: true, Allowed: true, Level: 1}
	if !automaticWorkload(d, q) {
		t.Fatal("eligible shortcut denied")
	}
	for _, mutate := range []func(*contract.Decision, *contract.Scope){
		func(d *contract.Decision, _ *contract.Scope) { d.AutoReadWorkload = false },
		func(d *contract.Decision, _ *contract.Scope) { d.Level = 2 },
		func(_ *contract.Decision, q *contract.Scope) { q.Intent = "review-change" },
		func(_ *contract.Decision, q *contract.Scope) { q.Intent = "" },
		func(_ *contract.Decision, q *contract.Scope) { q.Tools = append(q.Tools, "logs") },
		func(_ *contract.Decision, q *contract.Scope) { q.Fields = append(q.Fields, "logs") },
		func(_ *contract.Decision, q *contract.Scope) { q.ContextTarget = "" },
	} {
		decision, scope := d, q
		mutate(&decision, &scope)
		if automaticWorkload(decision, scope) {
			t.Fatal("unapproved scope bypassed preview")
		}
	}
}
