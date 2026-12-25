// Package monitor admits deterministic events under an installation delegation.
package monitor

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// Trigger carries no free-form evidence, prompt or caller-selected route.
// Origin is asserted by a trusted installation event adapter, never an AI tool.
type Trigger struct {
	EventID      string    `json:"eventId"`
	Source       string    `json:"source"`
	TargetUID    string    `json:"targetUid"`
	ObservedAt   time.Time `json:"observedAt"`
	RuleRevision int64     `json:"ruleRevision"`
	Origin       string    `json:"origin"`
	Transition   string    `json:"transition"`
}

type Authority func(context.Context, contract.Monitor) (*auth.User, contract.Decision, error)
type DispatchFunc func(context.Context, contract.Lease, contract.Monitor, contract.MonitorRun, func(context.Context) (*auth.User, contract.Decision, error)) (string, error)

type Repository interface {
	PutMonitor(context.Context, contract.Monitor) error
	Monitor(context.Context, string) (contract.Monitor, error)
	MonitorIDs(context.Context, string, string) ([]string, error)
	MonitorRunIDs(context.Context, string, int64) ([]string, error)
	MonitorRun(context.Context, string) (contract.MonitorRun, error)
	AdmitMonitor(context.Context, contract.MonitorRun, int) (string, error)
	ReviewMonitor(context.Context, string, string, int64) error
	CompleteMonitor(context.Context, contract.Lease, string, string) error
	BeginMonitorDispatch(context.Context, contract.Lease) error
}

type MonitorService struct {
	// Only a separately reviewed trigger source can use this binding.
	// Trigger and its HTTP event adapter remain read-only.
	canary    atomic.Pointer[remediation.Remediator]
	Pause     *ai.PauseController
	Store     Repository
	Authority Authority
	Send      DispatchFunc
	Deliver   DeliveryFunc
	Paused    func() bool
}

var eventID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$`)

func validConfig(c contract.MonitorConfig) bool {
	target := strings.Split(c.Target, "/")
	if c.IdentityID == "" || c.GrantID == "" || len(target) != 6 ||
		c.Source == "rollout" && target[2] != "deployments" ||
		!ValidCollection(c) || !c.Delivery.Valid() ||
		!slices.Contains([]string{"info", "warning", "critical"}, c.Severity) ||
		!c.Budget.ValidMaximum() || !c.Budget.CostKnown || c.Budget.Bytes > 1<<20 ||
		c.QueueSeconds < 10 || c.QueueSeconds > 900 || c.CooldownSeconds < 1 || c.CooldownSeconds > 86400 ||
		c.Audience != "owner" || !slices.Equal(c.Destinations, []string{"inbox"}) ||
		c.Maintenance == nil || len(c.Maintenance) > 16 {
		return false
	}
	for _, w := range c.Maintenance {
		if w.Start < 0 || w.Start >= 1440 || w.End < 0 || w.End > 1440 || w.Start == w.End {
			return false
		}
	}
	return true
}

func quiet(c contract.MonitorConfig, at time.Time) bool {
	t := at.UTC()
	n := 60*t.Hour() + t.Minute()
	for _, w := range c.Maintenance {
		if w.Start < w.End && n >= w.Start && n < w.End || w.Start > w.End && (n >= w.Start || n < w.End) {
			return true
		}
	}
	return false
}

func matches(m contract.Monitor, e Trigger, now time.Time) bool {
	p := strings.Split(m.Config.Target, "/")
	if len(p) != 6 || e.TargetUID != p[5] || e.Source != m.Config.Source || m.Revision != e.RuleRevision ||
		!eventID.MatchString(e.EventID) || e.ObservedAt.After(now) || now.Sub(e.ObservedAt) >= time.Duration(m.Config.QueueSeconds)*time.Second {
		return false
	}
	switch e.Source {
	case "alert":
		return e.Origin == "alertmanager" && e.Transition == "firing"
	case "rollout":
		return e.Origin == "controller" && e.Transition == "failed" && p[2] == "deployments"
	case "diagnostic":
		return e.Origin == "diagnostics" && e.Transition == "degraded"
	}
	return false
}

// Only a backend-generated delegation fingerprint may enter a durable job.
// A new rule, route, subject, membership or agent requires a fresh preview.
func (s *MonitorService) live(ctx context.Context, m contract.Monitor) (*auth.User, contract.Decision, error) {
	if s.Authority == nil || !validConfig(m.Config) || m.Config.Delivery.Incident && m.ClusterID != "local" ||
		m.Config.Delivery.RecipientID != "" && m.Config.Delivery.RecipientID != m.OwnerID {
		return nil, contract.Decision{}, contract.ErrDispatchDenied
	}
	u, d, err := s.Authority(ctx, m)
	if ctx.Err() != nil {
		return nil, contract.Decision{}, ctx.Err()
	}
	if err == nil && d.Allowed && d.Level >= 1 && u != nil && u.ID == m.OwnerID && u.SessionID == d.Scope.SessionID &&
		strings.HasPrefix(u.SessionID, "monitor:") && d.Scope.ActorID == m.OwnerID && d.Scope.ClusterID == m.ClusterID &&
		contract.ValidBudgetScope(d.Scope, time.Now()) && d.Scope.MaxBytes >= m.Config.Budget.Bytes &&
		slices.Equal(d.Scope.Targets, []string{m.Config.Target}) && slices.Equal(d.Scope.Fields, m.Config.Fields) {
		d.Scope.Groups = slices.Clone(u.KubernetesGroups)
		slices.Sort(d.Scope.Groups)
		if m.Revision == 0 || contract.SameScope(m.Pin, d.Scope) && slices.Equal(m.Pin.Groups, d.Scope.Groups) && m.Strict == d.Strict {
			if m.State == "active" {
				// A disable or reassignment can commit while the live checks
				// wait on Kubernetes. Never collect or notify on that snapshot.
				current, err := s.Store.Monitor(ctx, m.ID)
				if err != nil {
					return nil, contract.Decision{}, err
				}
				if current.State != "active" || current.Revision != m.Revision || current.OwnerID != m.OwnerID || current.ClusterID != m.ClusterID {
					return nil, contract.Decision{}, contract.ErrConflict
				}
			}
			return u, d, nil
		}
	}
	if m.State == "active" && m.Revision > 0 {
		m.State = "suspended"
		m.Revision++
		if saveErr := s.Store.PutMonitor(ctx, m); saveErr != nil {
			return nil, contract.Decision{}, saveErr
		}
	}
	return nil, contract.Decision{}, contract.ErrDispatchDenied
}

func (s *MonitorService) Trigger(ctx context.Context, id string, e Trigger) (string, error) {
	if s.Pause.Paused() {
		return "", contract.ErrDispatchDenied
	}
	m, err := s.Store.Monitor(ctx, id)
	if err != nil {
		return "", err
	}
	now := time.Now().UTC()
	if m.State != "active" || !matches(m, e, now) {
		return "", contract.ErrDispatchDenied
	}
	_, d, err := s.live(ctx, m)
	if err != nil {
		return "", err
	}
	if quiet(m.Config, now) || quiet(m.Config, e.ObservedAt) {
		return "", nil
	}
	return s.admit(ctx, m, d, e, nil)
}

func (s *MonitorService) admit(ctx context.Context, m contract.Monitor, d contract.Decision, e Trigger, result *contract.CollectionResult) (string, error) {
	prompt := summaryPrompt(m, result)
	if prompt == "" {
		return "", contract.ErrDispatchDenied
	}
	deadline := e.ObservedAt.UTC().Add(time.Duration(m.Config.QueueSeconds) * time.Second)
	if d.Scope.ExpiresAt.Before(deadline) {
		deadline = d.Scope.ExpiresAt
	}
	deadline = deadline.Truncate(time.Microsecond)
	q := d.Scope
	q.InvestigationID = uuid.NewString()
	q.Since, q.Until, q.ExpiresAt = e.ObservedAt.UTC(), deadline, deadline
	q.MaxBytes = m.Config.Budget.Bytes
	r := contract.MonitorRun{JobID: uuid.NewString(), MonitorID: m.ID, Revision: m.Revision,
		Scope: q, EventID: e.EventID, Source: e.Source, ObservedAt: q.Since, ExpiresAt: deadline,
		Held: d.Strict || !m.Config.Unattended, Prompt: prompt, Collection: result}
	return s.Store.AdmitMonitor(ctx, r, m.Config.CooldownSeconds)
}

func (s *MonitorService) Approve(ctx context.Context, u *auth.User, cluster, id, job string, rev int64) error {
	m, err := s.Get(ctx, u, cluster, id)
	if err != nil {
		return err
	}
	if u.ID != m.OwnerID || m.State != "active" || m.Revision != rev {
		return contract.ErrDispatchDenied
	}
	r, err := s.Store.MonitorRun(ctx, job)
	if err != nil || r.MonitorID != m.ID || r.Revision != rev || !r.Held || r.Approved || r.Status != "waiting" || r.Prompt == "" || r.Prompt != summaryPrompt(m, r.Collection) || !r.ExpiresAt.After(time.Now()) || quiet(m.Config, time.Now()) {
		return contract.ErrConflict
	}
	if _, _, err = s.live(ctx, m); err != nil {
		return err
	}
	return s.Store.ReviewMonitor(ctx, id, job, rev)
}

// Dispatch is invoked only from the mTLS lease channel. The admission check
// is repeated by the dispatcher immediately before each provider transfer.
func (s *MonitorService) Dispatch(ctx context.Context, l contract.Lease) error {
	if err := s.Store.BeginMonitorDispatch(ctx, l); err != nil {
		return err
	}
	r, err := s.Store.MonitorRun(ctx, l.JobID)
	if err != nil {
		return err
	}
	check := func(ctx context.Context) (*auth.User, contract.Decision, error) {
		m, err := s.Store.Monitor(ctx, r.MonitorID)
		if err != nil || m.State != "active" || m.Revision != r.Revision || r.Status != "running" ||
			!r.ExpiresAt.After(time.Now()) || quiet(m.Config, time.Now()) || r.Prompt == "" || r.Prompt != summaryPrompt(m, r.Collection) ||
			s.Paused != nil && s.Paused() ||
			(r.Held || m.Strict || !m.Config.Unattended) && !r.Approved {
			return nil, contract.Decision{}, contract.ErrDispatchDenied
		}
		return s.live(ctx, m)
	}
	m, err := s.Store.Monitor(ctx, r.MonitorID)
	if err != nil {
		return err
	}
	var finding string
	status := "failed"
	if _, _, err = check(ctx); err == nil && s.Send != nil {
		finding, err = s.Send(ctx, l, m, r, check)
		if err == nil {
			status = "completed"
		} else if !errors.Is(err, contract.ErrDispatchDenied) {
			status = "uncertain"
		}
	} else if err == nil {
		err = contract.ErrDispatchUnavailable
	}
	if err != nil {
		finding = ""
	}
	if finishErr := s.Store.CompleteMonitor(ctx, l, status, finding); finishErr != nil {
		return finishErr
	}
	if status == "completed" && m.Config.Delivery.Incident && deliveryEligible(r.Collection) {
		if s.Deliver == nil {
			return contract.ErrDispatchUnavailable
		}
		return s.Deliver(ctx, m, r, check)
	}
	return err
}

func deliveryEligible(c *contract.CollectionResult) bool {
	// A trusted event transition, a sampled error or a replica shortfall.
	// Model output can never cause a notification or cluster mutation.
	return c == nil || c.Logs != nil && c.Logs.Errors > 0 ||
		c.Replicas != nil && c.Ready != nil && *c.Ready < *c.Replicas
}
