package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type simulationRecorder interface {
	RecordSimulation(context.Context, contract.Monitor, remediation.Trial, string) error
}

// Replay only. A caller supplies a historical observation and hypothetical
// limits, never a principal, a write target or an executable instruction.
func (s *Server) handleAISimulation(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	repo, ok := s.AI.Store.(simulationRecorder)
	if !ok || !s.Config.AI.Simulation || s.Monitors == nil || s.AI.Pause == nil {
		aiUnavailable(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var input struct {
		Generation  string                  `json:"generation"`
		Revision    int64                   `json:"revision"`
		AsOf        time.Time               `json:"asOf"`
		Limits      remediation.Limits      `json:"limits"`
		Observation remediation.Observation `json:"observation"`
	}
	id := chi.URLParam(r, "id")
	s.aiAudited(w, r.WithContext(ctx), "remediation.simulate", &input, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if r.URL.RawQuery != "" || !validConnectionID(id) || input.Revision <= 0 || input.Generation == "" || input.AsOf.After(time.Now()) ||
			!remediation.ValidScenario(input.Limits, input.Observation, input.AsOf) {
			return nil, errAIInvalid
		}
		m, reveal, err := s.Monitors.InspectMonitor(ctx, u, e.ClusterID, id)
		if err != nil || !reveal || m.State != "active" || m.OwnerID != u.ID || m.ClusterID != e.ClusterID || m.ID != id {
			return nil, contract.ErrNoJob
		}
		if m.Revision != input.Revision || m.Pin.Generation != input.Generation {
			return nil, contract.ErrConflict
		}
		_, ns, name, uid, kind := ai.NativeTarget(m.Config.Target)
		if kind != "Deployment" || uid == "" || uid == "absent" || m.Config.IdentityID == "" {
			return nil, contract.ErrNoJob
		}
		e.BindingID = m.Pin.BindingID
		e.Target = id
		rule := remediation.Rule{Namespace: ns, Name: name, UID: uid, IdentityID: m.Config.IdentityID, Limits: input.Limits}
		trial := remediation.Trial{Rule: rule, Observation: input.Observation, AsOf: input.AsOf,
			Verdict: remediation.Evaluate(rule, input.Observation, input.AsOf)}
		if err := repo.RecordSimulation(ctx, m, trial, e.OperationID); err != nil {
			switch {
			case errors.Is(err, contract.ErrDispatchDenied):
				return nil, errors.New("AI simulation unavailable")
			case errors.Is(err, contract.ErrInvalidJob):
				return nil, errAIInvalid
			default:
				return nil, err
			}
		}
		e.Tool = "simulation." + trial.Verdict.Outcome
		return map[string]any{"id": e.OperationID, "trial": trial}, nil
	})
}
