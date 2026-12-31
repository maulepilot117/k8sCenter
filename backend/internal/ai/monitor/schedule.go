package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/native"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"k8s.io/client-go/rest"
)

type ScheduleStore interface {
	ClaimCollection(context.Context, time.Time) (contract.MonitorWindow, error)
	SetCollectionResult(context.Context, contract.MonitorWindow, string) error
	CollectionStatus(context.Context, string, int64) (contract.CollectionStatus, error)
}

type CollectionReader func(context.Context, contract.Monitor, contract.Decision, time.Time, time.Time) (contract.CollectionResult, error)

// The backend runs one bounded read at a time. PostgreSQL arbitrates repeated
// ticks and the existing background queue arbitrates all provider work.
type Scheduler struct {
	Service *MonitorService
	Store   ScheduleStore
	Read    CollectionReader
	Paused  func() bool
}

func (s *Scheduler) Tick(ctx context.Context, now time.Time) error {
	var claimed bool
	return s.tick(ctx, now, &claimed)
}
func (s *Scheduler) tick(ctx context.Context, now time.Time, claimed *bool) (err error) {
	if s == nil || s.Service == nil || s.Store == nil || s.Read == nil || s.Paused == nil || now.IsZero() {
		return contract.ErrDispatchUnavailable
	}
	if s.Paused() {
		return nil
	}
	ctx, stop, err := s.Service.Pause.Work(ctx)
	if err != nil {
		return nil
	}
	defer stop()
	now = now.UTC()
	started := time.Now()
	w, err := s.Store.ClaimCollection(ctx, now)
	if errors.Is(err, contract.ErrNoJob) {
		return nil
	}
	if err != nil {
		return err
	}
	*claimed = true
	status := "unavailable"
	defer func() {
		save, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer stop()
		if e := s.Store.SetCollectionResult(save, w, status); err == nil {
			err = e
		}
	}()
	m, err := s.Service.Store.Monitor(ctx, w.ID)
	if err != nil {
		return err
	}
	rule := m.Config.Collection
	if m.Revision != w.Revision || m.State != "active" || rule == nil || !validConfig(m.Config) || !WindowEnd(now, *rule).Equal(w.End) {
		return contract.ErrConflict
	}
	// Include time spent waiting on the checkpoint and definition reads.
	current := now.Add(time.Since(started))
	if !w.End.Add(time.Duration(m.Config.QueueSeconds) * time.Second).After(current) {
		status = "expired"
		return nil
	}
	start := w.End.Add(-time.Duration(rule.WindowSeconds) * time.Second)
	// Never read data from before activation or a maintenance interval.
	if start.Before(w.Start) || windowSuppressed(m.Config, start, current) {
		status = "suppressed"
		return nil
	}
	work, cancel := context.WithTimeout(ctx, time.Duration(rule.MaxSeconds)*time.Second)
	defer cancel()
	// The observer is shared with worker claims. Never consume a worker recovery permit.
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-ticker.C:
				if s.Paused() {
					cancel()
					return
				}
			}
		}
	}()
	result, err := s.processWindow(work, m, start, w.End)
	if s.Paused() || errors.Is(work.Err(), context.Canceled) {
		status = "paused"
		return work.Err()
	}
	if err != nil {
		return err
	}
	if work.Err() != nil {
		return work.Err()
	}
	// A changed definition, membership, route, policy or delegation during
	// collection cannot authorize a queued transfer under the old snapshot.
	_, d, err := s.Service.live(work, m)
	if err != nil {
		return err
	}
	if s.Paused() {
		status = "paused"
		return nil
	}
	event := Trigger{Source: m.Config.Source, EventID: fmt.Sprintf("window:%d:%d", m.Revision, w.End.Unix()), ObservedAt: w.End, RuleRevision: m.Revision}
	job, err := s.Service.admit(work, m, d, event, &result)
	if err != nil {
		return err
	}
	switch {
	case job == "":
		status = "suppressed"
	case d.Strict || !m.Config.Unattended:
		status = "held"
	default:
		status = "queued"
	}
	return nil
}

// Pod logs have a lower bound only. Include the lag since the window closed
// and reserve the full read duration before entering a maintenance interval.
func windowSuppressed(c contract.MonitorConfig, start, now time.Time) bool {
	until := now.Add(time.Duration(c.Collection.MaxSeconds) * time.Second)
	for at := start.UTC().Truncate(time.Minute); !at.After(until); at = at.Add(time.Minute) {
		if quiet(c, at) {
			return true
		}
	}
	return false
}

func (s *Scheduler) processWindow(ctx context.Context, m contract.Monitor, start, end time.Time) (contract.CollectionResult, error) {
	var empty contract.CollectionResult
	if s.Paused() {
		return empty, context.Canceled
	}
	_, d, err := s.Service.live(ctx, m)
	if err != nil {
		return empty, err
	}
	if s.Paused() {
		return empty, context.Canceled
	}
	d.Scope.Since, d.Scope.Until = start, d.Scope.ExpiresAt
	return s.Read(ctx, m, d, start, end)
}

const collectionInterval = 5 * time.Second

// Never run windows concurrently. Stop on an empty claim, an authority
// change or an error. No additional work starts past this tick's interval.
func drainDue(ctx context.Context, limit int, tick func(context.Context, time.Time, *bool) error) error {
	until := time.Now().Add(collectionInterval)
	for range limit {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		now := time.Now()
		if !now.Before(until) {
			break
		}
		work, cancel := context.WithTimeout(ctx, 35*time.Second)
		claimed := false
		err := tick(work, now, &claimed)
		cancel()
		if err != nil || !claimed {
			return err
		}
	}
	return nil
}

// RunCollection is started only for installations with an identity file.
// A slow window delays the next tick. No goroutines accumulate on a backlog.
func (s *Scheduler) RunCollection(ctx context.Context, failed func()) {
	ticker := time.NewTicker(collectionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := drainDue(ctx, 4, s.tick)
			if err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				failed()
			}
		}
	}
}

type CollectionClients interface {
	k8s.ClusterClients
	RESTConfigForCluster(context.Context, string, string, []string) (*rest.Config, error)
}

func NewCollection(service *MonitorService, clients CollectionClients) CollectionReader {
	return func(ctx context.Context, m contract.Monitor, d contract.Decision, start, end time.Time) (contract.CollectionResult, error) {
		var result contract.CollectionResult
		if clients == nil {
			return result, contract.ErrDispatchUnavailable
		}
		if m.Config.Source == "continuous" {
			logs, err := LogSummary(ctx, clients, m, d, start, end)
			if err != nil {
				return result, err
			}
			if logs.Lines == 0 {
				return result, contract.ErrDispatchUnavailable
			}
			result.Logs = &logs
			return result, nil
		}
		// Reuse the projected native Deployment read. The delegate collects
		// after both subjects pass live checks. No browser identity is stored.
		collector := native.Collector{Clients: clients, Authorize: func(ctx context.Context, scope contract.Scope, ref ai.ToolRef) (*auth.User, contract.Decision, error) {
			if ref.ID != "deployment-status" || ref.Version != 1 || !contract.SameScope(scope, d.Scope) {
				return nil, contract.Decision{}, contract.ErrDispatchDenied
			}
			u, live, err := service.live(ctx, m)
			if err != nil {
				return nil, contract.Decision{}, err
			}
			live.Scope.Since, live.Scope.Until = start, live.Scope.ExpiresAt
			return &auth.User{ID: u.ID, SessionID: u.SessionID, KubernetesUsername: "kubecenter-monitor:" + m.Config.IdentityID}, live, nil
		}}
		args, err := json.Marshal(map[string]string{"target": m.Config.Target})
		if err != nil {
			return result, err
		}
		evidence, err := collector.Collect(ctx, d.Scope, "deployment-status", args)
		if err != nil {
			return result, err
		}
		if len(evidence) != 1 || !evidence[0].Available || evidence[0].Incomplete || evidence[0].Truncated {
			return result, contract.ErrDispatchUnavailable
		}
		return readStatus(evidence[0].Sanitized)
	}
}

func readStatus(data []byte) (contract.CollectionResult, error) {
	var obj struct {
		Status struct {
			Replicas *int32 `json:"replicas"`
			Ready    *int32 `json:"readyReplicas"`
		} `json:"status"`
	}
	if json.Unmarshal(data, &obj) != nil || obj.Status.Replicas == nil || *obj.Status.Replicas < 0 || obj.Status.Ready != nil && *obj.Status.Ready < 0 {
		return contract.CollectionResult{}, contract.ErrDispatchUnavailable
	}
	// Kubernetes omits the optional readyReplicas counter when it is zero.
	if obj.Status.Ready == nil {
		obj.Status.Ready = new(int32)
	}
	return contract.CollectionResult{Replicas: obj.Status.Replicas, Ready: obj.Status.Ready}, nil
}
