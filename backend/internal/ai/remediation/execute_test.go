package remediation

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type canaryTarget struct {
	sample          Sample
	writes          int
	records, alerts []Status
	beforeFence     func()
	health          func(context.Context) (bool, error)
	lost, replay    bool
}

func (f *canaryTarget) Observe(context.Context, Permit, string) (Sample, error) {
	return f.sample, nil
}

func (f *canaryTarget) Scale(ctx context.Context, p Permit, sample Sample, replicas int, check, fence func(context.Context) error) error {
	if f.replay {
		return nil
	}
	if err := check(ctx); err != nil {
		return err
	}
	if f.beforeFence != nil {
		f.beforeFence()
	}
	if err := fence(ctx); err != nil {
		return err
	}
	if replicas != 5 || sample != f.sample || len(f.records) != 1 || f.records[0] != (Status{State: "running", OperationID: p.OperationID}) {
		return errors.New("bad target or missing intent")
	}
	f.writes++
	if f.lost {
		return errors.New("private cluster error")
	}
	return nil
}

func (f *canaryTarget) Healthy(ctx context.Context, _ Permit, _ Sample, _ int) (bool, error) {
	if f.health != nil {
		return f.health(ctx)
	}
	return true, nil
}

func canaryFixture() (Config, *canaryTarget) {
	r, o, _ := replayFixture()
	now := time.Now()
	r.WindowStart, r.WindowEnd, r.ExpiresAt = now.Add(-time.Minute), now.Add(time.Hour), now.Add(time.Hour)
	r.MaxAttempts, r.HealthDeadlineSeconds = 1, 2
	o.ObservedAt = now
	f := &canaryTarget{sample: Sample{Observation: o, Generation: 1, ObservationID: "event"}}
	p := Permit{Rule: r, MonitorID: "15505f91-1861-415b-ac17-da07a4678200", OperationID: "dbcb58b8-6cd7-49d7-b49f-eabc94bc68a8",
		ClusterID: "cluster", Generation: "generation", BindingID: "binding", MonitorRevision: 3, Level: 4, Approved: true,
		Disposable: true, OwnerID: "owner", ReviewerID: "reviewer", ReviewID: "review"}
	return Config{
		Enabled: true, Permit: p, Target: f,
		Work: func(ctx context.Context) (context.Context, context.CancelFunc, error) {
			work, cancel := context.WithCancel(ctx)
			return work, cancel, nil
		},
		Authorize: func(context.Context, string, string) (Permit, error) { return p, nil },
		Record:    func(ctx context.Context, s Status) error { f.records = append(f.records, s); return ctx.Err() },
		Notify:    func(ctx context.Context, s Status) error { f.alerts = append(f.alerts, s); return ctx.Err() },
	}, f
}

func TestAIStopOnUncertainty(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"disabled":             func(c *Config) { c.Enabled = false },
		"unapproved":           func(c *Config) { c.Permit.Approved = false },
		"self approval":        func(c *Config) { c.Permit.ReviewerID = c.Permit.OwnerID },
		"non disposable":       func(c *Config) { c.Permit.Disposable = false },
		"wrong level":          func(c *Config) { c.Permit.Level = 3 },
		"expired":              func(c *Config) { c.Permit.Rule.ExpiresAt = time.Now() },
		"multiple attempts":    func(c *Config) { c.Permit.Rule.MaxAttempts = 2 },
		"invalid receipt ID":   func(c *Config) { c.Permit.OperationID = "bad" },
		"missing notification": func(c *Config) { c.Notify = nil },
		"missing audit":        func(c *Config) { c.Record = nil },
		"missing work gate":    func(c *Config) { c.Work = nil },
		"missing authority":    func(c *Config) { c.Authorize = nil },
	} {
		t.Run(name, func(t *testing.T) {
			c, f := canaryFixture()
			change(&c)
			r := NewRemediator(c)
			if _, err := r.Execute(t.Context(), c.Permit.MonitorID, "event"); err == nil || r.Status().State != "locked" || f.writes != 0 || len(f.records) != 0 {
				t.Fatalf("invalid canary admitted: %+v %+v", r.Status(), f)
			}
		})
	}
	t.Run("healthy then simultaneous triggers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, f := canaryFixture()
			r := NewRemediator(c)
			run := func() (string, error) { return r.Execute(t.Context(), c.Permit.MonitorID, "event") }
			f.sample.Observation.Health = "healthy"
			if id, err := run(); err != nil || id != "" || r.Status().State != "ready" || len(f.records) != 0 || f.writes != 0 {
				t.Fatal("healthy no-op consumed permit")
			}
			f.sample.Observation.Health = "degraded"
			f.beforeFence = func() { synctest.Wait() }
			checks := 0
			f.health = func(context.Context) (bool, error) { checks++; return checks == 2, nil }
			results := make(chan string, 16)
			for range cap(results) {
				go func() {
					id, err := run()
					if (err == nil) != (id == c.Permit.OperationID) {
						t.Error("missing or unexpected receipt")
					}
					results <- id
				}()
			}
			successes := 0
			for range cap(results) {
				if <-results != "" {
					successes++
				}
			}
			if _, err := run(); err == nil || successes != 1 || f.writes != 1 || checks != 2 || r.Status().Reason != "limit_reached" ||
				len(f.records) != 2 || f.records[1] != r.Status() || len(f.alerts) != 1 || f.alerts[0] != r.Status() {
				t.Fatalf("broken single-use guarantee: successes=%d %+v %+v", successes, r.Status(), f)
			}
		})
	})
	for _, tc := range []struct {
		name, reason string
		writes       int
		setup        func(*Config, *canaryTarget)
	}{
		{"lost response", "uncertain", 1, func(_ *Config, f *canaryTarget) { f.lost = true }},
		{"receipt replay", "uncertain", 0, func(_ *Config, f *canaryTarget) { f.replay = true }},
		{"missing intent", "unavailable", 0, func(c *Config, f *canaryTarget) {
			c.Record = func(_ context.Context, s Status) error {
				f.records = append(f.records, s)
				if s.State == "running" {
					return errors.New("offline")
				}
				return nil
			}
		}},
		{"replaced observation", "unsafe", 0, func(_ *Config, f *canaryTarget) { f.sample.ObservationID = "other" }},
		{"missing telemetry", "unsafe", 0, func(_ *Config, f *canaryTarget) { f.sample.Observation.CPUPercent = nil }},
		{"global pause before run", "unavailable", 0, func(c *Config, _ *canaryTarget) {
			c.Work = func(context.Context) (context.Context, context.CancelFunc, error) {
				return nil, nil, errors.New("paused")
			}
		}},
		{"global pause at fence", "access_changed", 0, func(c *Config, f *canaryTarget) {
			c.Work = func(ctx context.Context) (context.Context, context.CancelFunc, error) {
				work, pause := context.WithCancel(ctx)
				f.beforeFence = pause
				return work, pause, nil
			}
		}},
		{"stale at fence", "access_changed", 0, func(_ *Config, f *canaryTarget) {
			f.sample.Observation.ObservedAt = time.Now().Add(-time.Minute)
			f.beforeFence = func() { time.Sleep(time.Millisecond) }
		}},
		{"terminal audit unavailable", "limit_reached", 1, func(c *Config, f *canaryTarget) {
			c.Record = func(ctx context.Context, s Status) error {
				f.records = append(f.records, s)
				if s.State == "stopped" {
					<-ctx.Done()
				}
				return ctx.Err()
			}
		}},
		{"alert unavailable", "limit_reached", 1, func(c *Config, f *canaryTarget) {
			c.Notify = func(ctx context.Context, s Status) error {
				f.alerts = append(f.alerts, s)
				return errors.New("offline")
			}
		}},
		{"approval revoked", "access_changed", 0, func(c *Config, f *canaryTarget) {
			p := c.Permit
			c.Authorize = func(context.Context, string, string) (Permit, error) { return p, nil }
			f.beforeFence = func() { p.MonitorRevision++ }
		}},
		{"unexpected impact", "impact", 1, func(_ *Config, f *canaryTarget) {
			f.health = func(context.Context) (bool, error) { return false, errors.New("HPA") }
		}},
		{"verification timeout", "health_failed", 1, func(_ *Config, f *canaryTarget) { f.health = func(context.Context) (bool, error) { return false, nil } }},
		{"late success", "health_failed", 1, func(_ *Config, f *canaryTarget) {
			f.health = func(context.Context) (bool, error) { time.Sleep(3 * time.Second); return true, nil }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, f := canaryFixture()
				tc.setup(&c, f)
				r := NewRemediator(c)
				for range 2 {
					id, err := r.Execute(t.Context(), c.Permit.MonitorID, "event")
					if err == nil || id != "" || err.Error() == "private cluster error" {
						t.Fatal("unexpected success or raw error")
					}
				}
				if s := r.Status(); s.State != "stopped" || s.Reason != tc.reason || f.writes != tc.writes ||
					len(f.alerts) != 1 || f.alerts[0] != s || len(f.records) == 0 || f.records[len(f.records)-1] != s {
					t.Fatalf("bad trip: %+v %+v", s, f)
				}
			})
		})
	}
	for _, phase := range []string{"ready", "fence", "health"} {
		t.Run("operator stop during "+phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, f := canaryFixture()
				r := NewRemediator(c)
				stop := func() {
					if err := r.Stop(t.Context()); err != nil {
						t.Error(err)
					}
				}
				wantWrites := 0
				switch phase {
				case "ready":
					stop()
				case "fence":
					f.beforeFence = stop
				case "health":
					wantWrites = 1
					f.health = func(ctx context.Context) (bool, error) { go stop(); <-ctx.Done(); return true, nil }
				}
				for range 2 {
					if _, err := r.Execute(t.Context(), c.Permit.MonitorID, "event"); err == nil {
						t.Fatal("resumed without review")
					}
				}
				stop()
				if s := r.Status(); s.Reason != "operator_stop" || f.writes != wantWrites || len(f.alerts) != 1 || f.alerts[0] != s || f.records[len(f.records)-1] != s {
					t.Fatalf("bad stop: %+v %+v", s, f)
				}
			})
		})
	}
}
