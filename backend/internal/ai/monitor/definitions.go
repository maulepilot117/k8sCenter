package monitor

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// Change never accepts authority, pins or approval from the client. Every
// edit produces a draft. Activation is a separate review of that revision.
type Change struct {
	Revision int64                   `json:"revision"`
	Action   string                  `json:"action"`
	Config   *contract.MonitorConfig `json:"config,omitempty"`
	OwnerID  string                  `json:"ownerId,omitempty"`
}

func (s *MonitorService) preview(ctx context.Context, id, owner, cluster string, c contract.MonitorConfig) (contract.Monitor, error) {
	m := contract.Monitor{ID: id, OwnerID: owner, ClusterID: cluster, State: "draft", Config: c}
	if !validConfig(c) {
		return contract.Monitor{}, contract.ErrInvalidJob
	}
	_, d, err := s.live(ctx, m)
	if err != nil {
		return contract.Monitor{}, err
	}
	m.Pin, m.Strict = d.Scope, d.Strict
	return m, nil
}

func (s *MonitorService) Create(ctx context.Context, u *auth.User, cluster string, c contract.MonitorConfig) (contract.Monitor, error) {
	if u == nil || u.ID == "" || cluster == "" || u.Scope != "" {
		return contract.Monitor{}, contract.ErrDispatchDenied
	}
	m, err := s.preview(ctx, uuid.NewString(), u.ID, cluster, c)
	if err != nil {
		return contract.Monitor{}, err
	}
	m.Revision = 1
	return m, s.Store.PutMonitor(ctx, m)
}

func (s *MonitorService) Get(ctx context.Context, u *auth.User, cluster, id string) (contract.Monitor, error) {
	m, err := s.Store.Monitor(ctx, id)
	if err != nil {
		return contract.Monitor{}, err
	}
	if u == nil || u.ID == "" || u.Scope != "" || cluster == "" || m.ClusterID != cluster || m.OwnerID != u.ID && !auth.IsAdmin(u) {
		return contract.Monitor{}, contract.ErrNoJob
	}
	return m, nil
}

// InspectMonitor separates management access from permission to see targets
// and run IDs. A revoked owner can still see the revision needed to disable.
func (s *MonitorService) InspectMonitor(ctx context.Context, u *auth.User, cluster, id string) (contract.Monitor, bool, error) {
	m, err := s.Get(ctx, u, cluster, id)
	if err != nil || m.OwnerID != u.ID || (m.State != "active" && m.State != "draft") {
		return m, false, err
	}
	_, _, authErr := s.live(ctx, m)
	current, err := s.Get(ctx, u, cluster, id)
	return current, err == nil && authErr == nil && current.Revision == m.Revision, err
}

func (s *MonitorService) Change(ctx context.Context, u *auth.User, cluster, id string, x Change) (contract.Monitor, error) {
	m, err := s.Get(ctx, u, cluster, id)
	if err != nil {
		return contract.Monitor{}, err
	}
	if m.Revision != x.Revision {
		return contract.Monitor{}, contract.ErrConflict
	}
	if x.Action != "reassign" && x.OwnerID != "" {
		return contract.Monitor{}, contract.ErrInvalidJob
	}
	switch x.Action {
	case "activate":
		if x.Config != nil || m.State != "draft" || u.ID != m.OwnerID {
			return contract.Monitor{}, contract.ErrConflict
		}
		if _, _, err = s.live(ctx, m); err != nil {
			return contract.Monitor{}, err
		}
		m.State = "active"
	case "disable":
		if x.Config != nil {
			return contract.Monitor{}, contract.ErrInvalidJob
		}
		// A disable cannot clear a suspension and bypass administrator review.
		if m.State == "suspended" || m.State == "disabled" {
			return m, nil
		}
		m.State = "disabled"
	case "edit", "reassign":
		if x.Config == nil {
			return contract.Monitor{}, contract.ErrInvalidJob
		}
		owner := m.OwnerID
		if x.Action == "reassign" {
			if !auth.IsAdmin(u) || x.OwnerID == "" {
				return contract.Monitor{}, contract.ErrDispatchDenied
			}
			owner = x.OwnerID
		} else if u.ID != owner || m.State == "suspended" {
			return contract.Monitor{}, contract.ErrDispatchDenied
		}
		m, err = s.preview(ctx, id, owner, cluster, *x.Config)
		if err != nil {
			return contract.Monitor{}, err
		}
	default:
		return contract.Monitor{}, contract.ErrInvalidJob
	}
	m.Revision = x.Revision + 1
	return m, s.Store.PutMonitor(ctx, m)
}

// Run never authorizes an administrator to retrieve another owner's finding.
func (s *MonitorService) Run(ctx context.Context, u *auth.User, cluster, id, job string) (contract.MonitorRun, error) {
	m, err := s.Get(ctx, u, cluster, id)
	if err != nil || m.OwnerID != u.ID || m.State != "active" {
		return contract.MonitorRun{}, contract.ErrNoJob
	}
	if _, _, err = s.live(ctx, m); err != nil {
		if errors.Is(err, contract.ErrConflict) {
			return contract.MonitorRun{}, contract.ErrNoJob
		}
		return contract.MonitorRun{}, err
	}
	r, err := s.Store.MonitorRun(ctx, job)
	if err != nil || r.MonitorID != m.ID || r.Revision != m.Revision || r.Scope.ActorID != u.ID || r.Scope.ClusterID != cluster {
		return contract.MonitorRun{}, contract.ErrNoJob
	}
	if r.Held && !r.Approved && !r.ExpiresAt.After(time.Now()) {
		return contract.MonitorRun{}, contract.ErrNoJob
	}
	// Authorization and decryption may outlast a disable or reassignment.
	// The old encrypted run is still valid historical data in either case.
	current, err := s.Get(ctx, u, cluster, id)
	if err != nil || current.State != "active" || current.OwnerID != u.ID || current.Revision != r.Revision {
		return contract.MonitorRun{}, contract.ErrNoJob
	}
	return r, nil
}
