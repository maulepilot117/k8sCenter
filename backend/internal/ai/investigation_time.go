package ai

import (
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// Zero means no optional execution cap. Neither a pause nor a handoff
// changes the absolute session, grant, memory, or persisted job fence.
func narrowerDuration(a, b time.Duration) time.Duration {
	if a == 0 || b > 0 && b < a {
		return b
	}
	return a
}

// Interactive runs are serialized by investigation.mu, including handoff.
// Store an adjusted start so that a later switch to a limited agent also
// accounts for work previously performed by an unlimited agent.
func (l *runLimit) pause(now time.Time) {
	if l.interactive && l.pausedAt.IsZero() {
		l.pausedAt = now
	}
}

func (l *runLimit) resume(now time.Time) {
	if !l.pausedAt.IsZero() {
		l.started = l.started.Add(now.Sub(l.pausedAt))
		l.pausedAt = time.Time{}
	}
}

func (l *runLimit) clockNow(now time.Time) time.Time {
	if !l.pausedAt.IsZero() {
		return l.pausedAt
	}
	return now
}

func (l *runLimit) executionEnd() time.Time {
	if l.duration > 0 && l.started.Add(l.duration).Before(l.deadline) {
		return l.started.Add(l.duration)
	}
	return l.deadline
}

func (r *investigation) available(now time.Time) bool {
	if !now.Before(r.deadline) || r.run == nil {
		return false
	}
	l := r.run.limit
	if l == nil || !l.interactive {
		return true
	}
	if !l.clockNow(now).Before(l.executionEnd()) {
		return false
	}
	// An approval can expire before a worker can claim its wake.
	if r.h.State == "awaiting_consent" && r.consent.ID != "" {
		return now.Before(r.consent.ExpiresAt)
	}
	if l.pausedAt.IsZero() {
		return true
	}
	if r.h.State == "awaiting_consent" {
		return now.Before(r.preview.PreviewedAt.Add(contract.ConsentLifetime))
	}
	// Release idle handles so completed conversations cannot exhaust the
	// interactive slots. Retained history still follows its retention policy.
	return now.Before(l.pausedAt.Add(contract.ConsentLifetime))
}

func (r *investigation) timing(v *InvestigationView) {
	l := r.run.limit
	if l == nil || !l.interactive {
		return
	}
	if v.State == "awaiting_consent" {
		end := r.preview.PreviewedAt.Add(contract.ConsentLifetime)
		if r.deadline.Before(end) {
			end = r.deadline
		}
		v.ApprovalExpiresAt = &end
	}
	if (v.State == "complete" || v.State == "paused") && !l.pausedAt.IsZero() {
		end := l.pausedAt.Add(contract.ConsentLifetime)
		if r.deadline.Before(end) {
			end = r.deadline
		}
		v.IdleExpiresAt = &end
	}
	if l.duration == 0 {
		return
	}
	if l.pausedAt.IsZero() {
		end := l.executionEnd().UTC()
		v.ActiveDeadline = &end
	} else {
		remaining := l.started.Add(l.duration).Sub(l.pausedAt)
		seconds := int((remaining + time.Second - 1) / time.Second)
		v.PausedSeconds = &seconds
	}
}

func (r *investigation) timeoutReason(now time.Time) string {
	end := r.run.limit.executionEnd()
	if !now.Before(end) && end.Before(r.deadline) {
		return "active_timeout"
	}
	return ""
}
