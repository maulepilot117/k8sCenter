package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	mcp "github.com/kubecenter/kubecenter/internal/ai/mcp/schema"
)

func fixture() (Definition, []Tool, Run) {
	const raw = `{"annotations":{"readOnlyHint":true},"inputSchema":{"additionalProperties":false,"properties":{"count":{"type":"integer"},"ready":{"type":"boolean"}},"required":["count","ready"],"type":"object"},"name":"check","outputSchema":{"additionalProperties":false,"properties":{"count":{"type":"integer"},"ready":{"type":"boolean"}},"required":["count","ready"],"type":"object"}}`
	tool := Tool{
		ID: "check", Name: "check", Protocol: mcp.Protocol, State: "active", Reviewer: "operator", CredentialVersion: 3,
		Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(raw))),
		Review: mcp.Review{ServerActors: []string{"member"}, ToolActors: []string{"member"},
			ServerReview: "reviewed", ToolReview: "reviewed", Definition: json.RawMessage(raw)},
	}
	def := Definition{ID: "status", Version: 1, Actors: []string{"member"}, Budget: 5, Steps: []Step{
		{ID: "start", ToolID: tool.ID, Digest: tool.Digest, Timeout: 2, Inputs: map[string]Input{"count": {Value: json.RawMessage("0")}, "ready": {Value: json.RawMessage("false")}}},
		{ID: "end", ToolID: tool.ID, Digest: tool.Digest, Timeout: 3, Inputs: map[string]Input{"count": {From: "start", Field: "count"}, "ready": {From: "start", Field: "ready"}}},
	}}
	run := Run{ID: "run", WorkflowID: def.ID, Version: def.Version, State: "ready", Budget: def.Budget, Epoch: 1,
		ExpiresAt: time.Now().Add(time.Minute), Credentials: map[string]int64{tool.ID: 3}}
	return def, []Tool{tool}, run
}

func result(step Step) Result {
	return Result{Step: step.ID, ToolID: step.ToolID, Digest: step.Digest, Output: json.RawMessage(`{"count":4,"ready":true}`)}
}

func TestAIStepAuthority(t *testing.T) {
	var cyclesAccepted, repeatedWrites, postCancelCalls int
	cycle, tools, _ := fixture()
	cycle.Steps[0].Inputs["count"] = Input{From: "end", Field: "count"}
	if _, err := Compile(cycle, tools); err == nil {
		cyclesAccepted++
	}

	def, tools, run := fixture()
	w, err := Compile(def, tools)
	if err != nil {
		t.Fatal(err)
	}
	// The server supplies a lease bound to the single approved step.
	approvedNext := run.Next
	revoked := errors.New("lease revoked")
	gate := func(context.Context) error {
		if run.Next != approvedNext {
			return revoked
		}
		return nil
	}
	calls := 0
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	invoke := func(ctx context.Context, s Step, args json.RawMessage) (Result, error) {
		if ctx.Err() != nil {
			postCancelCalls++
		}
		calls++
		if string(args) != `{"count":0,"ready":false}` {
			t.Fatalf("literal arguments: %s", args)
		}
		return result(s), nil
	}
	out, err := RunStep(ctx, w, tools, run, gate, invoke)
	if err != nil || calls != 1 {
		t.Fatalf("first call: %v, %d", err, calls)
	}
	run.Next, run.Results, run.Spent = 1, []Result{out}, 2
	if _, err = RunStep(ctx, w, tools, run, gate, invoke); !errors.Is(err, revoked) {
		t.Fatalf("stale lease: %v", err)
	}
	repeatedWrites = calls - 1
	approvedNext = 1
	run.Spent = 3 // A previous reservation left too little for another attempt.
	if _, err = RunStep(ctx, w, tools, run, gate, invoke); err == nil || calls != 1 {
		t.Fatal("spent past budget")
	}
	run.Spent = 2
	out, err = RunStep(ctx, w, tools, run, gate, func(ctx context.Context, s Step, args json.RawMessage) (Result, error) {
		calls++
		if string(args) != `{"count":4,"ready":true}` {
			t.Fatalf("mapped arguments: %s", args)
		}
		cancel()
		return result(s), nil
	})
	if !errors.Is(err, context.Canceled) || out.Output != nil || calls != 2 {
		t.Fatalf("cancelled output: %+v %v", out, err)
	}
	if _, err = RunStep(ctx, w, tools, run, gate, invoke); !errors.Is(err, context.Canceled) {
		t.Fatalf("retry: %v", err)
	}
	if cyclesAccepted != 0 || repeatedWrites != 0 || postCancelCalls != 0 || calls != 2 {
		t.Fatalf("cyclesAccepted=%d repeatedWrites=%d postCancelCalls=%d calls=%d", cyclesAccepted, repeatedWrites, postCancelCalls, calls)
	}
}
func TestPrepareAndValidateLineage(t *testing.T) {
	d, tools, run := fixture()
	w, err := Compile(d, tools)
	if err != nil {
		t.Fatal(err)
	}
	r := result(w.Steps[0])
	if err := ValidateResult(w, tools, run, r); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{}`, `null`, `{"count":true,"ready":true}`, `{"count":5,"count":7,"ready":true}`, `{"count":4,"ready":"yes"}`, `{"count":4,"ready":true,"extra":1}`, `{"count":9007199254740992,"ready":true}`} {
		invalid := r
		invalid.Output = json.RawMessage(bad)
		if ValidateResult(w, tools, run, invalid) == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	for name, change := range map[string]func(*Run){
		"missing history": func(r *Run) { r.Results = nil },
		"invalid step":    func(r *Run) { r.Results[0].Step = "end" },
		"invalid tool":    func(r *Run) { r.Results[0].ToolID = "other" },
		"invalid digest":  func(r *Run) { r.Results[0].Digest = "other" },
		"invalid output":  func(r *Run) { r.Results[0].Output = nil },
		"unpaid step":     func(r *Run) { r.Spent = 1 },
		"expanded budget": func(r *Run) { r.Budget++ },
		"wrong revision":  func(r *Run) { r.Version++ },
		"wrong workflow":  func(r *Run) { r.WorkflowID = "other" },
		"expired":         func(r *Run) { r.ExpiresAt = time.Now() },
		"revoked":         func(r *Run) { r.Credentials = nil },
		"rotated":         func(r *Run) { r.Credentials = map[string]int64{"check": 4} },
		"claimed":         func(r *Run) { r.State = "running" },
		"paused":          func(r *Run) { r.State = "paused" },
		"cancelled":       func(r *Run) { r.State = "cancelled" },
	} {
		t.Run(name, func(t *testing.T) {
			next := run
			next.Next, next.Spent, next.Results = 1, 2, []Result{r}
			change(&next)
			if _, _, err := Prepare(w, tools, next); err == nil {
				t.Error("accepted invalid run")
			}
		})
	}
}

func TestRunStepRechecksLeaseAndTimeout(t *testing.T) {
	d, tools, r := fixture()
	w, err := Compile(d, tools)
	if err != nil {
		t.Fatal(err)
	}
	revoked := errors.New("revoked")
	called := false
	gate := func(context.Context) error {
		if called {
			return revoked
		}
		return nil
	}
	out, err := RunStep(t.Context(), w, tools, r, gate, func(ctx context.Context, s Step, _ json.RawMessage) (Result, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 2*time.Second {
			t.Error("missing step timeout")
		}
		called = true
		return result(s), nil
	})
	if !called || !errors.Is(err, revoked) || out.Output != nil {
		t.Fatalf("stale output: %+v %v", out, err)
	}

	called = false
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = RunStep(ctx, w, tools, r, func(context.Context) error { cancel(); return nil }, func(context.Context, Step, json.RawMessage) (Result, error) {
		called = true
		return Result{}, nil
	})
	if called || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled in gate: %v %v", called, err)
	}
}

func TestRunStepRejectsUnsafeResponse(t *testing.T) {
	d, tools, r := fixture()
	w, err := Compile(d, tools)
	if err != nil {
		t.Fatal(err)
	}
	r.ExpiresAt = time.Now().Add(time.Second)
	audit := errors.New("audit failed")
	for _, failure := range []error{audit, nil} {
		checks := 0
		gate := func(context.Context) error { checks++; return nil }
		out, err := RunStep(t.Context(), w, tools, r, gate, func(ctx context.Context, s Step, _ json.RawMessage) (Result, error) {
			if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(r.ExpiresAt) {
				t.Fatal("deadline extends past run expiry")
			}
			return result(w.Steps[1]), failure
		})
		if checks != 2 || out.Output != nil || err == nil || failure != nil && !errors.Is(err, failure) {
			t.Fatalf("checks=%d output=%+v err=%v", checks, out, err)
		}
	}
}
