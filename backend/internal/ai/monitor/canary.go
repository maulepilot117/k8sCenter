package monitor

import (
	"context"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
	"github.com/kubecenter/kubecenter/internal/config"
)

// BindCanary pins the sole reviewed permit for the lifetime of the service.
// The installation switch cannot populate the authority, event or target.
// This release supplies those dependencies only in the isolated launch test.
func (s *MonitorService) BindCanary(install config.AIConfig, c remediation.Config, event func(context.Context, string) (Trigger, error)) error {
	if !install.Enabled || !install.RemediationCanary || !c.Enabled || s.Pause == nil || s.Paused == nil ||
		s.Store == nil || c.Authorize == nil || event == nil {
		return contract.ErrDispatchDenied
	}
	review := c.Authorize
	c.Work = s.Pause.Work
	c.Authorize = func(ctx context.Context, monitorID, observationID string) (remediation.Permit, error) {
		var zero remediation.Permit
		if s.Pause.Paused() || s.Paused() {
			return zero, contract.ErrDispatchDenied
		}
		p, err := review(ctx, monitorID, observationID)
		if err != nil || p != c.Permit || monitorID != p.MonitorID {
			return zero, contract.ErrDispatchDenied
		}
		e, err := event(ctx, observationID)
		if err != nil || e.EventID != observationID {
			return zero, contract.ErrDispatchDenied
		}
		m, err := s.Store.Monitor(ctx, monitorID)
		r := p.Rule
		if err != nil || m.ID != monitorID || m.State != "active" || m.Revision != p.MonitorRevision || m.OwnerID != p.OwnerID ||
			m.ClusterID != p.ClusterID || m.Pin.BindingID != p.BindingID || m.Pin.Generation != p.Generation ||
			m.Config.IdentityID != r.IdentityID || m.Config.Target != "apps/v1/deployments/"+r.Namespace+"/"+r.Name+"/"+r.UID ||
			m.Strict || !m.Config.Unattended {
			return zero, contract.ErrDispatchDenied
		}
		// Live monitor access is necessary but never grants level 4 itself.
		_, decision, err := s.live(ctx, m)
		if err != nil || decision.Level != 4 {
			return zero, contract.ErrDispatchDenied
		}
		// Monitor access checks can block while an independent approval is revoked.
		current, err := review(ctx, monitorID, observationID)
		now := time.Now()
		if err != nil || current != p || !matches(m, e, now) || now.Sub(e.ObservedAt) > time.Minute ||
			quiet(m.Config, now) || quiet(m.Config, e.ObservedAt) || s.Paused() || s.Pause.Paused() {
			return zero, contract.ErrDispatchDenied
		}
		return p, nil
	}
	engine := remediation.NewRemediator(c)
	if engine.Status().State != "ready" || !s.canary.CompareAndSwap(nil, engine) {
		return contract.ErrConflict
	}
	return nil
}

// TriggerCanary is deliberately separate from the user-submitted event path.
// Neither a simulation nor an ordinary monitor job can reach it.
func (s *MonitorService) TriggerCanary(ctx context.Context, monitorID, observationID string) (string, error) {
	if engine := s.canary.Load(); engine != nil {
		return engine.Execute(ctx, monitorID, observationID)
	}
	return "", contract.ErrDispatchDenied
}

func (s *MonitorService) CanaryStatus() remediation.Status {
	if s != nil {
		if engine := s.canary.Load(); engine != nil {
			return engine.Status()
		}
	}
	return remediation.Status{State: "locked", Reason: "awaiting_review"}
}

func (s *MonitorService) StopCanary(ctx context.Context) error {
	if s != nil {
		if engine := s.canary.Load(); engine != nil {
			return engine.Stop(ctx)
		}
	}
	return contract.ErrDispatchDenied
}
