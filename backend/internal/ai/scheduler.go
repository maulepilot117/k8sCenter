package ai

import (
	"context"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type schedulerStore interface {
	ClaimScheduled(context.Context, string, string, func() bool) (contract.Lease, error)
	Renew(context.Context, contract.Lease) (contract.Lease, error)
}

// PressureSample uses percentages from 0 to 100. Report the oldest input's
// observation time and set Unavailable if any required metric is missing.
type PressureSample struct {
	ObservedAt                                           time.Time
	CPUBusy, MemoryAvailable, IOWait                     float64
	DBP95                                                time.Duration
	KubernetesPressure, Unavailable                      bool
	ProcessCPU                                           float64
	ProcessRSSBytes, ProcessReadBytes, ProcessWriteBytes uint64
}

type PressurePolicy struct {
	SampleInterval, MaxAge                    time.Duration
	MaxCPUBusy, MinMemoryAvailable, MaxIOWait float64
	MaxDBP95                                  time.Duration
	PauseAfter, ResumeAfter                   int
}

func DefaultPressurePolicy() PressurePolicy {
	return PressurePolicy{
		SampleInterval: 15 * time.Second, MaxAge: time.Minute,
		MaxCPUBusy: 85, MinMemoryAvailable: 15, MaxIOWait: 20,
		MaxDBP95: 500 * time.Millisecond, PauseAfter: 3, ResumeAfter: 5,
	}
}

// Scheduler is shared by the workers polling one backend. The store owns
// priority and the cross-replica slot limits.
type Scheduler struct {
	Pause                   *PauseController
	store                   schedulerStore
	policy                  PressurePolicy
	mu                      sync.Mutex
	last                    time.Time
	lastWorkerAt            time.Time
	lastInteractiveWorkerAt time.Time
	latest                  PressureSample
	high, healthy           int
	paused, permit          bool
}

// NewScheduler accepts a complete policy. Invalid policies disable
// background dispatch while leaving interactive work available.
func NewScheduler(store schedulerStore, policy PressurePolicy) *Scheduler {
	if policy.SampleInterval <= 0 || policy.MaxAge < policy.SampleInterval ||
		policy.PauseAfter <= 0 || policy.ResumeAfter <= 0 || policy.MaxDBP95 <= 0 ||
		!pressurePercent(policy.MaxCPUBusy) || !pressurePercent(policy.MinMemoryAvailable) ||
		!pressurePercent(policy.MaxIOWait) {
		return &Scheduler{store: store}
	}
	return &Scheduler{store: store, policy: policy}
}

func pressurePercent(v float64) bool { return v >= 0 && v <= 100 }

func (s *Scheduler) pause() {
	s.paused, s.permit = true, false
	s.high, s.healthy = 0, 0
}

// Observe applies immediate stops even between samples. Repeated monitor
// reads cannot advance either consecutive-sample counter.
func (s *Scheduler) Observe(sample PressureSample) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now, p := time.Now(), s.policy
	stale := sample.ObservedAt.IsZero() || sample.ObservedAt.After(now) || now.Sub(sample.ObservedAt) > p.MaxAge
	if p.SampleInterval == 0 || stale || sample.Unavailable ||
		!pressurePercent(sample.CPUBusy) || !pressurePercent(sample.MemoryAvailable) ||
		!pressurePercent(sample.IOWait) || !pressurePercent(sample.ProcessCPU) || sample.DBP95 < 0 {
		// Keep invalid values (including NaNs) out of the Operations response.
		sample = PressureSample{ObservedAt: sample.ObservedAt, Unavailable: true, KubernetesPressure: sample.KubernetesPressure}
	}
	if sample.KubernetesPressure || sample.Unavailable {
		s.latest = sample
		// Late healthy observations from before a failure cannot count
		// towards recovery, even before the first successful sample.
		if stale {
			s.last = now
		} else if sample.ObservedAt.After(s.last) {
			s.last = sample.ObservedAt
		}
		s.pause()
		return
	}
	if !s.last.IsZero() && now.Sub(s.last) > p.MaxAge {
		s.pause()
	}
	if sample.ObservedAt.Sub(s.last) < p.SampleInterval {
		return
	}
	s.last, s.latest = sample.ObservedAt, sample
	if sample.CPUBusy > p.MaxCPUBusy || sample.MemoryAvailable < p.MinMemoryAvailable ||
		sample.IOWait > p.MaxIOWait || sample.DBP95 > p.MaxDBP95 {
		s.high++
		if s.paused || s.high >= p.PauseAfter {
			s.pause()
		}
		return
	}
	s.high = 0
	if s.paused {
		s.healthy++
		// After one healthy window, allow one background-capable claim
		// per fresh sample. Lift the limit after another healthy window.
		s.permit = s.healthy >= p.ResumeAfter
		if s.healthy-p.ResumeAfter >= p.ResumeAfter {
			s.paused = false
		}
	}
}

// Pressure returns only aggregate telemetry, without consuming a recovery
// permit or making any calls to the cluster or database.
func (s *Scheduler) Pressure() PressureStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.latest
	age := time.Since(p.ObservedAt)
	stale := p.ObservedAt.IsZero() || age < 0 || age > s.policy.MaxAge
	return PressureStatus{
		LastWorkerAt:            s.lastWorkerAt,
		LastInteractiveWorkerAt: s.lastInteractiveWorkerAt,
		ObservedAt:              p.ObservedAt.UTC(),
		Stale:                   stale,
		Unavailable:             p.Unavailable || p.ObservedAt.IsZero(),
		KubernetesPressure:      p.KubernetesPressure,
		Paused:                  stale || s.paused,
		Recovering:              !stale && s.paused && s.healthy >= s.policy.ResumeAfter && s.policy.ResumeAfter > 0,
		CPUBusy:                 p.CPUBusy,
		MemoryAvailable:         p.MemoryAvailable,
		IOWait:                  p.IOWait,
		DBP95Ms:                 float64(p.DBP95) / float64(time.Millisecond),
		ProcessCPU:              p.ProcessCPU,
		ProcessRSSBytes:         p.ProcessRSSBytes,
		ProcessReadBytes:        p.ProcessReadBytes,
		ProcessWriteBytes:       p.ProcessWriteBytes,
	}
}

func (s *Scheduler) allowBackground() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.last.IsZero() || time.Since(s.last) > s.policy.MaxAge {
		s.pause()
	}
	if !s.paused {
		return true
	}
	allow := s.permit
	s.permit = false
	return allow
}

// Claim lets the store check pressure after waiting for the queue lock.
func (s *Scheduler) Claim(ctx context.Context, workerID, pool string) (contract.Lease, error) {
	s.mu.Lock()
	s.lastWorkerAt = time.Now().UTC()
	if pool == "interactive" || pool == "shared" {
		s.lastInteractiveWorkerAt = s.lastWorkerAt
	}
	s.mu.Unlock()
	if s.Pause.Paused() {
		return contract.Lease{}, contract.ErrNoJob
	}
	return s.store.ClaimScheduled(ctx, workerID, pool, s.allowBackground)
}

// WithHeartbeat runs work for a freshly claimed lease. The operation must
// respect cancellation. Local expiry stops work conservatively even during a
// blocked renewal. The store still fences every mutation using database time.
func (s *Scheduler) WithHeartbeat(ctx context.Context, lease contract.Lease, run func(context.Context) error) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if !lease.ExpiresAt.After(time.Now()) {
		return contract.ErrLeaseLost
	}
	ctx, cancel := context.WithCancelCause(ctx)
	expiry := time.AfterFunc(time.Until(lease.ExpiresAt), func() { cancel(contract.ErrLeaseLost) })
	defer expiry.Stop()
	ticker := time.NewTicker(contract.HeartbeatInterval)
	done := make(chan struct{})
	defer func() {
		ticker.Stop()
		cancel(nil)
		<-done
	}()
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				renewCtx, stop := context.WithTimeout(ctx, contract.HeartbeatInterval)
				next, err := s.store.Renew(renewCtx, lease)
				stop()
				if err != nil {
					cancel(err)
					return
				}
				if !expiry.Stop() || !lease.ExpiresAt.After(time.Now()) || !next.ExpiresAt.After(time.Now()) {
					cancel(contract.ErrLeaseLost)
					return
				}
				lease = next
				expiry.Reset(time.Until(lease.ExpiresAt))
			}
		}
	}()
	err := run(ctx)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}
