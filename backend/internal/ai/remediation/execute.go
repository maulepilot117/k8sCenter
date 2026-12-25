package remediation

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

var errClosed = errors.New("remediation canary unavailable")

// Remediator serializes one reviewed Deployment UID. The authority owns
// uniqueness of the permit, including across restarts. The receipt owns
// idempotency of the conditional write.
type Remediator struct {
	config Config
	mu     sync.Mutex
	status Status
	cancel context.CancelFunc
}

func NewRemediator(c Config) *Remediator {
	r := &Remediator{status: Status{State: "locked", Reason: "awaiting_review"}}
	if c.Enabled && c.Work != nil && c.Authorize != nil && c.Target != nil && c.Record != nil && c.Notify != nil && validCanaryPermit(c.Permit, time.Now()) {
		r.config = c
		r.status = Status{State: "ready"}
	}
	return r
}

func validCanaryPermit(p Permit, now time.Time) bool {
	for _, raw := range []string{p.OperationID, p.MonitorID} {
		id, err := uuid.Parse(raw)
		if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 || id.String() != raw {
			return false
		}
	}
	r := p.Rule
	for _, id := range []string{p.ClusterID, p.Generation, p.BindingID, p.OwnerID, p.ReviewerID, p.ReviewID, r.Namespace, r.Name, r.IdentityID, r.UID} {
		if id == "" || strings.TrimSpace(id) != id {
			return false
		}
	}
	return p.Approved && p.Disposable && p.Level == 4 && p.MonitorRevision > 0 &&
		!strings.EqualFold(p.OwnerID, p.ReviewerID) && r.MaxAttempts == 1 && r.Effect == "scale-up" &&
		r.HealthDeadlineSeconds >= 1 && r.HealthDeadlineSeconds <= 900 &&
		!r.WindowStart.IsZero() && !now.Before(r.WindowStart) && now.Before(r.WindowEnd) && now.Before(r.ExpiresAt)
}

func (r *Remediator) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Stop is permanent. A running Execute owns the terminal audit and alert,
// so a pending intent record cannot arrive after its terminal record.
func (r *Remediator) Stop(ctx context.Context) error {
	r.mu.Lock()
	if r.status.State != "running" && r.status.State != "ready" {
		r.mu.Unlock()
		return nil
	}
	s := Status{State: "stopped", Reason: "operator_stop", OperationID: r.config.Permit.OperationID}
	r.status = s
	cancel := r.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		return nil
	}
	return r.publishCanary(ctx, s)
}

// Execute admits only a trusted trigger for this permit. Concurrent triggers
// are discarded. Only a confirmed no-op leaves the canary armed.
func (r *Remediator) Execute(ctx context.Context, ruleID, observationID string) (string, error) {
	c := r.config
	if ruleID != c.Permit.MonitorID || strings.TrimSpace(observationID) == "" {
		return "", errClosed
	}
	r.mu.Lock()
	if r.status.State != "ready" {
		r.mu.Unlock()
		return "", errClosed
	}
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	intent := Status{State: "running", OperationID: c.Permit.OperationID}
	r.status, r.cancel = intent, cancel
	r.mu.Unlock()

	work, release, err := c.Work(run)
	if release != nil {
		defer release()
	}
	if err != nil || work == nil || release == nil || canaryExpired(work) {
		return r.finishCanary(run, "unavailable")
	}
	return r.runCanary(work, intent, observationID)
}

func (r *Remediator) runCanary(work context.Context, intent Status, observationID string) (string, error) {
	c, p := r.config, r.config.Permit
	authorized := func(ctx context.Context) bool {
		if canaryExpired(ctx) {
			return false
		}
		live, err := c.Authorize(ctx, p.MonitorID, observationID)
		return err == nil && live == p && validCanaryPermit(live, time.Now()) && !canaryExpired(ctx)
	}

	preflight, cancel := context.WithTimeout(work, 30*time.Second)
	defer cancel()
	if !authorized(preflight) {
		return r.finishCanary(work, "access_changed")
	}
	sample, err := c.Target.Observe(preflight, p, observationID)
	now := time.Now()
	if err != nil || canaryExpired(preflight) || sample.Generation < 1 || sample.ObservationID != observationID ||
		!ValidScenario(p.Rule.Limits, sample.Observation, now) {
		return r.finishCanary(work, "unsafe")
	}
	verdict := Evaluate(p.Rule, sample.Observation, now)
	switch verdict.Outcome {
	case "no-op":
		return r.finishCanary(work, "")
	case "eligible":
	default:
		return r.finishCanary(work, "unsafe")
	}
	if err := c.Record(preflight, intent); err != nil || canaryExpired(preflight) {
		return r.finishCanary(work, "unavailable")
	}

	// Charge the receipt, final checks and write against the same deadline
	// as verification. A lost or slow response never buys more time.
	ctx, stop := context.WithTimeout(work, time.Duration(p.Rule.HealthDeadlineSeconds)*time.Second)
	defer stop()
	var claimed, passed, denied atomic.Bool
	check := func(write context.Context) error {
		if canaryExpired(ctx) || !authorized(write) {
			denied.Store(true)
			return errClosed
		}
		fresh := Evaluate(p.Rule, sample.Observation, time.Now())
		if fresh.Outcome != "eligible" || fresh.TargetReplicas != verdict.TargetReplicas ||
			r.Status().State != "running" || canaryExpired(ctx) || canaryExpired(write) {
			denied.Store(true)
			return errClosed
		}
		return nil
	}
	// The ownership reads can block. Only the dispatch fence consumes the
	// one write claim, and it must repeat every live check after those reads.
	fence := func(write context.Context) error {
		if !claimed.CompareAndSwap(false, true) || denied.Load() || check(write) != nil {
			return errClosed
		}
		passed.Store(true)
		return nil
	}
	err = c.Target.Scale(ctx, p, sample, verdict.TargetReplicas, check, fence)
	if denied.Load() {
		return r.finishCanary(ctx, "access_changed")
	}
	if err != nil || !passed.Load() || canaryExpired(ctx) {
		return r.finishCanary(ctx, "uncertain")
	}
	return r.finishCanary(ctx, verifyHealth(ctx, c, sample, verdict.TargetReplicas, authorized))
}

func (r *Remediator) finishCanary(ctx context.Context, reason string) (string, error) {
	r.mu.Lock()
	r.cancel = nil
	if r.status.State == "running" {
		if (reason == "" || reason == "limit_reached") && canaryExpired(ctx) {
			reason = "uncertain"
		}
		if reason == "" {
			r.status = Status{State: "ready"}
			r.mu.Unlock()
			return "", nil
		}
		r.status.State, r.status.Reason = "stopped", reason
	}
	s := r.status
	r.mu.Unlock()
	if err := r.publishCanary(ctx, s); err != nil || s.Reason != "limit_reached" {
		return "", errClosed
	}
	return s.OperationID, nil
}

// Cancellation must not suppress the outcome or operator alert. Give each
// its own small budget even if the other sink is down.
func (r *Remediator) publishCanary(ctx context.Context, s Status) error {
	send := func(fn func(context.Context, Status) error) bool {
		out, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		return fn(out, s) == nil && !canaryExpired(out)
	}
	recorded := send(r.config.Record)
	notified := send(r.config.Notify)
	if !recorded || !notified {
		return errClosed
	}
	return nil
}
