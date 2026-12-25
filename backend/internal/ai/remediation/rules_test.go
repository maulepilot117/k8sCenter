package remediation

import (
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func replayFixture() (Rule, Observation, time.Time) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	rule := Rule{
		Namespace: "app", Name: "web", UID: "opaque-uid", IdentityID: "operator",
		Limits: Limits{
			Effect: "scale-up", MinReplicas: 2, MaxReplicas: 8, Delta: 2,
			CPUThreshold: 80, CooldownSeconds: 120, MaxAttempts: 3, HealthDeadlineSeconds: 90,
			WindowStart: now.Add(-time.Hour), WindowEnd: now.Add(time.Hour), ExpiresAt: now.Add(time.Hour),
		},
	}
	observation := Observation{
		UID: rule.UID, ResourceVersion: "42", Health: "degraded", Controller: "none",
		ObservedAt: now, Replicas: new(3), CPUPercent: new(80), Attempts: new(0), ActiveOperations: new(0),
	}
	return rule, observation, now
}

func TestAIValidScenario(t *testing.T) {
	r, o, now := replayFixture()
	o.UID = strings.Repeat("aZ-1_.0X", 16)
	o.ResourceVersion = strings.Repeat("0", 32)
	if !ValidScenario(r.Limits, o, now) || !ValidScenario(r.Limits, Observation{}, now) {
		t.Fatal("bounded and incomplete observations should both be replayable")
	}
	o.Health, o.Controller = "unknown", "hpa"
	if !ValidScenario(r.Limits, o, now) {
		t.Fatal("known unsafe scenario should be replayable")
	}
	if ValidScenario(r.Limits, o, time.Time{}) || ValidScenario(Limits{Effect: "delete"}, o, now) {
		t.Fatal("accepted missing replay time or forbidden effect")
	}
	// Offset +24:00 cannot be recorded as an RFC3339 timestamp in JSON.
	badTime := now.In(time.FixedZone("invalid", 24*60*60))
	badLimits := r.Limits
	badLimits.WindowStart = badTime
	if ValidScenario(r.Limits, o, badTime) || ValidScenario(badLimits, o, now) {
		t.Fatal("accepted an unrecordable timestamp")
	}
	for name, change := range map[string]func(*Observation){
		"bad observed time":      func(o *Observation) { o.ObservedAt = badTime },
		"invalid offset at zero": func(o *Observation) { o.ObservedAt = time.Time{}.In(badTime.Location()) },
		"bad last attempt":       func(o *Observation) { o.LastAttemptAt = &badTime },
		"free text UID":          func(o *Observation) { o.UID = "paste here" },
		"non ASCII UID":          func(o *Observation) { o.UID = "é" },
		"long UID":               func(o *Observation) { o.UID += "a" },
		"long version":           func(o *Observation) { o.ResourceVersion += "0" },
		"text version":           func(o *Observation) { o.ResourceVersion = "ax" },
		"health":                 func(o *Observation) { o.Health = "notes" },
		"controller":             func(o *Observation) { o.Controller = "notes" },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := o
			change(&invalid)
			if ValidScenario(r.Limits, invalid, now) {
				t.Fatal("accepted unstructured observation")
			}
		})
	}
}

func TestAISimulateOnly(t *testing.T) {
	actualWrites, rejectedUnsafeCases := 0, 0
	traceRecorded := true
	for _, tc := range []struct {
		name   string
		change func(*Rule, *Observation)
		failed string
	}{
		{"missing metrics", func(_ *Rule, o *Observation) { o.CPUPercent = nil }, "CPU reading valid"},
		{"replaced Deployment", func(_ *Rule, o *Observation) { o.UID = "replacement" }, "Deployment UID matches"},
		{"autoscaler active", func(_ *Rule, o *Observation) { o.Controller = "hpa" }, "No autoscaler"},
		{"expired", func(r *Rule, o *Observation) { r.ExpiresAt = o.ObservedAt }, "Authorization current"},
		{"cooldown", func(_ *Rule, o *Observation) {
			o.Attempts = new(1)
			o.LastAttemptAt = new(o.ObservedAt.Add(-time.Minute))
		}, "Cooldown elapsed"},
		{"healthy", func(_ *Rule, o *Observation) { o.Health = "healthy" }, "Health degraded"},
	} {
		r, o, now := replayFixture()
		tc.change(&r, &o)
		got := Evaluate(r, o, now)
		// Evaluation has no client or writer. The only writable replica state
		// it receives is the snapshot itself, which must stay untouched.
		if *o.Replicas != 3 {
			actualWrites++
		}
		if got.Outcome == "blocked" {
			rejectedUnsafeCases++
		}
		want := "blocked"
		if tc.name == "healthy" {
			want = "no-op"
		}
		if got.Outcome != want || got.TargetReplicas != 0 {
			t.Errorf("%s: got %+v, want %s without target", tc.name, got, want)
		}
		if !slices.Contains(got.Checks, Check{Name: tc.failed, Passed: false}) {
			traceRecorded = false
			t.Errorf("%s: expected failed predicate %q, got %+v", tc.name, tc.failed, got.Checks)
		}
	}
	if !(actualWrites == 0 && rejectedUnsafeCases == 5 && traceRecorded) {
		t.Fatalf("writes=%d rejected=%d trace=%t", actualWrites, rejectedUnsafeCases, traceRecorded)
	}
}

func TestAIEligibleScaleUp(t *testing.T) {
	r, o, now := replayFixture()
	r.WindowStart = now
	r.WindowEnd = now.Add(90 * time.Second)
	r.ExpiresAt = r.WindowEnd
	o.ObservedAt = now.Add(-time.Minute)
	o.LastAttemptAt = new(now.Add(-2 * time.Minute))
	o.Attempts = new(2)
	o.Replicas = new(6)
	got := Evaluate(r, o, now)
	if got.Outcome != "eligible" || got.TargetReplicas != 8 || len(got.Checks) == 0 {
		t.Fatalf("want eligible at inclusive limits, got %+v", got)
	}
	for _, check := range got.Checks {
		if !check.Passed || check.Name == "" {
			t.Errorf("invalid positive trace: %+v", check)
		}
	}
	if !reflect.DeepEqual(got, Evaluate(r, o, now)) || *o.Replicas != 6 {
		t.Error("replay mutated the evidence or returned a different verdict")
	}
	*o.CPUPercent = 79
	if low := Evaluate(r, o, now); low.Outcome != "no-op" || low.TargetReplicas != 0 ||
		!slices.Contains(low.Checks, Check{Name: "CPU threshold met", Passed: false}) {
		t.Errorf("below threshold: %+v", low)
	}
}

func TestAIBlockedEvidence(t *testing.T) {
	for name, change := range map[string]func(*Observation){
		"missing uid":             func(o *Observation) { o.UID = "" },
		"missing version":         func(o *Observation) { o.ResourceVersion = " " },
		"unknown health":          func(o *Observation) { o.Health = "unknown" },
		"unknown controller":      func(o *Observation) { o.Controller = "unknown" },
		"missing controller":      func(o *Observation) { o.Controller = "" },
		"missing timestamp":       func(o *Observation) { o.ObservedAt = time.Time{} },
		"future":                  func(o *Observation) { o.ObservedAt = o.ObservedAt.Add(time.Nanosecond) },
		"stale":                   func(o *Observation) { o.ObservedAt = o.ObservedAt.Add(-time.Minute - time.Nanosecond) },
		"missing replicas":        func(o *Observation) { o.Replicas = nil },
		"below minimum":           func(o *Observation) { o.Replicas = new(1) },
		"delta exceeds limit":     func(o *Observation) { o.Replicas = new(7) },
		"replica overflow":        func(o *Observation) { o.Replicas = new(math.MaxInt) },
		"negative CPU":            func(o *Observation) { o.CPUPercent = new(-1) },
		"CPU above capacity":      func(o *Observation) { o.CPUPercent = new(101) },
		"missing attempts":        func(o *Observation) { o.Attempts = nil },
		"negative attempts":       func(o *Observation) { o.Attempts = new(-1) },
		"missing last attempt":    func(o *Observation) { o.Attempts = new(1) },
		"unexpected last attempt": func(o *Observation) { o.LastAttemptAt = new(o.ObservedAt.Add(-time.Hour)) },
		"invalid last attempt":    func(o *Observation) { o.Attempts = new(1); o.LastAttemptAt = new(time.Time) },
		"future last attempt":     func(o *Observation) { o.Attempts = new(1); o.LastAttemptAt = new(o.ObservedAt.Add(time.Hour)) },
		"budget exhausted":        func(o *Observation) { o.Attempts = new(3); o.LastAttemptAt = new(o.ObservedAt.Add(-time.Hour)) },
		"missing concurrency":     func(o *Observation) { o.ActiveOperations = nil },
		"negative concurrency":    func(o *Observation) { o.ActiveOperations = new(-1) },
		"operation running":       func(o *Observation) { o.ActiveOperations = new(1) },
		"unsafe healthy":          func(o *Observation) { o.Health = "healthy"; o.Controller = "hpa" },
	} {
		t.Run(name, func(t *testing.T) {
			r, o, now := replayFixture()
			change(&o)
			got := Evaluate(r, o, now)
			if got.Outcome != "blocked" || got.TargetReplicas != 0 ||
				!slices.ContainsFunc(got.Checks, func(c Check) bool { return !c.Passed }) {
				t.Errorf("expected blocked with evidence, got %+v", got)
			}
		})
	}
}

func TestAIRuleBounds(t *testing.T) {
	for name, change := range map[string]func(*Rule){
		"missing namespace":       func(r *Rule) { r.Namespace = "" },
		"missing deployment":      func(r *Rule) { r.Name = "" },
		"missing identity":        func(r *Rule) { r.IdentityID = " " },
		"missing uid":             func(r *Rule) { r.UID = "" },
		"delete":                  func(r *Rule) { r.Effect = "delete" },
		"scale down":              func(r *Rule) { r.Effect = "scale-down" },
		"RBAC":                    func(r *Rule) { r.Effect = "rbac" },
		"min":                     func(r *Rule) { r.MinReplicas = 0 },
		"max":                     func(r *Rule) { r.MaxReplicas = 1001 },
		"inverted":                func(r *Rule) { r.MaxReplicas = 1 },
		"delta zero":              func(r *Rule) { r.Delta = 0 },
		"delta excessive":         func(r *Rule) { r.MaxReplicas = 100; r.Delta = 6 },
		"delta overflow":          func(r *Rule) { r.Delta = math.MaxInt },
		"threshold low":           func(r *Rule) { r.CPUThreshold = 0 },
		"threshold high":          func(r *Rule) { r.CPUThreshold = 101 },
		"cooldown short":          func(r *Rule) { r.CooldownSeconds = 59 },
		"cooldown long":           func(r *Rule) { r.CooldownSeconds = 86401 },
		"attempts low":            func(r *Rule) { r.MaxAttempts = 0 },
		"attempts high":           func(r *Rule) { r.MaxAttempts = 11 },
		"deadline short":          func(r *Rule) { r.HealthDeadlineSeconds = 0 },
		"deadline long":           func(r *Rule) { r.HealthDeadlineSeconds = 901 },
		"deadline overflow":       func(r *Rule) { r.HealthDeadlineSeconds = math.MaxInt },
		"missing window":          func(r *Rule) { r.WindowStart = time.Time{} },
		"not open":                func(r *Rule) { r.WindowStart = r.WindowEnd.Add(-time.Minute) },
		"closed":                  func(r *Rule) { r.WindowEnd = r.WindowStart.Add(time.Hour) },
		"deadline outside window": func(r *Rule) { r.WindowEnd = r.WindowStart.Add(time.Hour + 89*time.Second) },
		"deadline after expiry":   func(r *Rule) { r.ExpiresAt = r.WindowStart.Add(time.Hour + 89*time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			r, o, now := replayFixture()
			change(&r)
			got := Evaluate(r, o, now)
			if got.Outcome != "blocked" || got.TargetReplicas != 0 {
				t.Errorf("expected blocked, got %+v", got)
			}
		})
	}
}
