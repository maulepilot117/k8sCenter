package ai

import (
	"context"
	"errors"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// The shared pool offers a background job unless restricted to interactive.
type schedulerQueue struct {
	waitForLock func()
	renew       func(context.Context, contract.Lease) (contract.Lease, error)
}

func (q schedulerQueue) ClaimScheduled(_ context.Context, workerID, pool string, allowBackground func() bool) (contract.Lease, error) {
	if q.waitForLock != nil {
		q.waitForLock()
	}
	jobID := "background"
	if pool == "interactive" || !allowBackground() {
		if pool == "background" {
			return contract.Lease{}, contract.ErrNoJob
		}
		jobID = "interactive"
	}
	return contract.Lease{JobID: jobID, WorkerID: workerID, Epoch: 1, ExpiresAt: time.Now().Add(30 * time.Second)}, nil
}

func TestAISchedulerPressureDuringClaim(t *testing.T) {
	var s *Scheduler
	s = NewScheduler(schedulerQueue{waitForLock: func() {
		s.Observe(PressureSample{KubernetesPressure: true, ObservedAt: time.Now()})
	}}, DefaultPressurePolicy())
	s.Observe(healthyPressure())
	wantClaim(t, s, "shared", "interactive")
}

func (q schedulerQueue) Renew(ctx context.Context, lease contract.Lease) (contract.Lease, error) {
	return q.renew(ctx, lease)
}

func healthyPressure() PressureSample {
	return PressureSample{ObservedAt: time.Now(), CPUBusy: 85, MemoryAvailable: 15, IOWait: 20, DBP95: 500 * time.Millisecond}
}

func wantClaim(t *testing.T, scheduler *Scheduler, pool, want string) {
	t.Helper()
	got, err := scheduler.Claim(t.Context(), "worker", pool)
	if want == "" && errors.Is(err, contract.ErrNoJob) {
		return
	}
	if err != nil || got.JobID != want || got.WorkerID != "worker" {
		t.Fatalf("claim %s got %+v, %v, want %q", pool, got, err, want)
	}
}

func TestAIPressure(t *testing.T) {
	t.Run("observer", testPressureObserver)
	t.Run("monitor failures", testPressureFailures)
	t.Run("database window", testPressureDBWindow)
	t.Run("pre-outage samples cannot restart dispatch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
			s.Observe(PressureSample{ObservedAt: time.Now(), Unavailable: true})
			for i := 4; i >= 0; i-- {
				p := healthyPressure()
				p.ObservedAt = p.ObservedAt.Add(-time.Duration(i) * 15 * time.Second)
				s.Observe(p)
			}
			wantClaim(t, s, "background", "")
		})
	})
	for name, overload := range map[string]func(*PressureSample){
		"CPU":      func(p *PressureSample) { p.CPUBusy = 85.1 },
		"memory":   func(p *PressureSample) { p.MemoryAvailable = 14.9 },
		"IO":       func(p *PressureSample) { p.IOWait = 20.1 },
		"database": func(p *PressureSample) { p.DBP95 += time.Millisecond },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
				for i := range 6 {
					p := healthyPressure()
					if i != 2 {
						overload(&p)
					}
					s.Observe(p)
					s.Observe(p) // Duplicate observations cannot advance the counter.
					if i < 5 {
						wantClaim(t, s, "shared", "background")
					} else {
						wantClaim(t, s, "shared", "interactive")
						wantClaim(t, s, "background", "")
						wantClaim(t, s, "interactive", "interactive")
					}
					time.Sleep(15 * time.Second)
				}
			})
		})
	}
	for name, change := range map[string]func(*PressureSample){
		"kubernetes":  func(p *PressureSample) { p.KubernetesPressure = true },
		"unavailable": func(p *PressureSample) { p.Unavailable = true },
		"missing":     func(p *PressureSample) { p.ObservedAt = time.Time{} },
		"old":         func(p *PressureSample) { p.ObservedAt = time.Now().Add(-time.Minute - time.Nanosecond) },
		"future":      func(p *PressureSample) { p.ObservedAt = time.Now().Add(time.Minute) },
		"invalid":     func(p *PressureSample) { p.CPUBusy = math.NaN() },
	} {
		t.Run(name, func(t *testing.T) {
			s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
			s.Observe(healthyPressure())
			wantClaim(t, s, "shared", "background")
			p := healthyPressure()
			change(&p)
			s.Observe(p)
			wantClaim(t, s, "shared", "interactive")
		})
	}
}

func TestAISchedulerRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
		wantClaim(t, s, "shared", "interactive")
		for i := 1; i <= 10; i++ {
			time.Sleep(15 * time.Second)
			s.Observe(healthyPressure())
			wantClaim(t, s, "interactive", "interactive")
			if i < 5 {
				wantClaim(t, s, "background", "")
				continue
			}
			wantClaim(t, s, "background", "background")
			if i < 10 {
				wantClaim(t, s, "shared", "interactive")
			} else {
				wantClaim(t, s, "shared", "background")
			}
		}
		time.Sleep(time.Minute)
		wantClaim(t, s, "background", "background")
		time.Sleep(time.Nanosecond)
		wantClaim(t, s, "background", "")
		s.Observe(healthyPressure())
		wantClaim(t, s, "background", "")
	})
}

func TestAISchedulerCustomPressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		policy := DefaultPressurePolicy()
		policy.MaxCPUBusy = 80
		policy.PauseAfter = 2
		policy.SampleInterval = time.Second
		s := NewScheduler(schedulerQueue{}, policy)
		s.Observe(healthyPressure())
		time.Sleep(time.Millisecond)
		s.Observe(healthyPressure())
		wantClaim(t, s, "background", "background")
		time.Sleep(time.Second)
		s.Observe(healthyPressure())
		wantClaim(t, s, "background", "")
	})
}

func TestAISchedulerHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		original := contract.Lease{JobID: "job", WorkerID: "worker", Epoch: 7, ExpiresAt: time.Now().Add(30 * time.Second)}
		expected := original
		start := time.Now()
		store := schedulerQueue{renew: func(_ context.Context, lease contract.Lease) (contract.Lease, error) {
			if lease != expected {
				t.Errorf("renewed %+v, want %+v", lease, expected)
			}
			switch time.Since(start) {
			case 10 * time.Second:
				expected.ExpiresAt = expected.ExpiresAt.Add(10 * time.Second)
				return expected, nil
			case 20 * time.Second:
				return contract.Lease{}, contract.ErrLeaseLost
			default:
				t.Errorf("unexpected renewal at %s", time.Since(start))
				return contract.Lease{}, contract.ErrLeaseLost
			}
		}}
		s := NewScheduler(store, DefaultPressurePolicy())
		err := s.WithHeartbeat(t.Context(), original, func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(25 * time.Second):
				return errors.New("operation outlived lease loss")
			}
		})
		if !errors.Is(err, contract.ErrLeaseLost) || time.Since(start) != 20*time.Second {
			t.Fatalf("stopped after %s with %v", time.Since(start), err)
		}
	})
}

func TestAISchedulerHeartbeatStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := contract.Lease{JobID: "job", WorkerID: "worker", Epoch: 1, ExpiresAt: time.Now().Add(30 * time.Second)}
		renewing := make(chan struct{})
		done := make(chan struct{})
		s := NewScheduler(schedulerQueue{renew: func(ctx context.Context, _ contract.Lease) (contract.Lease, error) {
			close(renewing)
			<-ctx.Done()
			close(done)
			return contract.Lease{}, ctx.Err()
		}}, DefaultPressurePolicy())
		operationErr := errors.New("operation stopped")
		err := s.WithHeartbeat(t.Context(), lease, func(ctx context.Context) error {
			select {
			case <-renewing:
				return operationErr
			case <-time.After(11 * time.Second):
				return errors.New("missing renewal")
			}
		})
		if !errors.Is(err, operationErr) {
			t.Fatalf("operation returned %v", err)
		}
		select {
		case <-done:
		default:
			t.Fatal("renewal still running after return")
		}
	})
}

func TestAISchedulerHeartbeatTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lease := contract.Lease{JobID: "job", WorkerID: "worker", Epoch: 1, ExpiresAt: time.Now().Add(30 * time.Second)}
		s := NewScheduler(schedulerQueue{renew: func(ctx context.Context, _ contract.Lease) (contract.Lease, error) {
			<-ctx.Done()
			return contract.Lease{}, ctx.Err()
		}}, DefaultPressurePolicy())
		err := s.WithHeartbeat(t.Context(), lease, func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(30 * time.Second):
				return errors.New("hung renewal allowed operation past expiry")
			}
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("renewal timeout returned %v", err)
		}
	})
}

func TestAISchedulerConcurrentRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewScheduler(schedulerQueue{}, DefaultPressurePolicy())
		s.Observe(PressureSample{Unavailable: true})
		for range 5 {
			time.Sleep(15 * time.Second)
			s.Observe(healthyPressure())
		}
		const workers = 20
		results := make(chan error, workers)
		for range workers {
			go func() {
				_, err := s.Claim(t.Context(), "worker", "background")
				results <- err
			}()
		}
		admitted := 0
		for range workers {
			if err := <-results; err == nil {
				admitted++
			} else if !errors.Is(err, contract.ErrNoJob) {
				t.Fatalf("unexpected claim error %v", err)
			}
		}
		if admitted != 1 {
			t.Fatalf("recovery admitted %d workers, want one", admitted)
		}
	})
}

func TestAISchedulerInvalidPolicy(t *testing.T) {
	for name, change := range map[string]func(*PressurePolicy){
		"NaN":      func(p *PressurePolicy) { p.MaxCPUBusy = math.NaN() },
		"interval": func(p *PressurePolicy) { p.SampleInterval = 0 },
		"counter":  func(p *PressurePolicy) { p.ResumeAfter = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			policy := DefaultPressurePolicy()
			change(&policy)
			s := NewScheduler(schedulerQueue{}, policy)
			s.Observe(healthyPressure())
			wantClaim(t, s, "shared", "interactive")
		})
	}
}

func TestAISchedulerLeaseExpiry(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		initial, renewed, want time.Duration
	}{
		{"expired", 0, 0, 0},
		{"before first tick", time.Second, 0, time.Second},
		{"blocked renewal", 11 * time.Second, 0, 11 * time.Second},
		{"new deadline", 11 * time.Second, 13 * time.Second, 13 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				lease := contract.Lease{JobID: "job", WorkerID: "worker", Epoch: 1, ExpiresAt: start.Add(tc.initial)}
				s := NewScheduler(schedulerQueue{renew: func(ctx context.Context, l contract.Lease) (contract.Lease, error) {
					if tc.renewed == 0 {
						<-ctx.Done()
						return contract.Lease{}, ctx.Err()
					}
					l.ExpiresAt = start.Add(tc.renewed)
					return l, nil
				}}, DefaultPressurePolicy())
				err := s.WithHeartbeat(t.Context(), lease, func(ctx context.Context) error {
					if tc.initial == 0 {
						t.Fatal("started work on expired lease")
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(15 * time.Second):
						return errors.New("operation exceeded deadline")
					}
				})
				if !errors.Is(err, contract.ErrLeaseLost) || time.Since(start) != tc.want {
					t.Fatalf("stopped after %s with %v, want lease loss at %s", time.Since(start), err, tc.want)
				}
			})
		})
	}
}
