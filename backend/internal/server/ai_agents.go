package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
)

func (s *Server) registerAIAgents(admin chi.Router) {
	for _, path := range []string{"", "/{id}/revisions", "/{id}/revisions/{revision}"} {
		admin.Get("/ai/admin/agents"+path, aiAdmission(4, 60, s.handleAIAgentList))
		admin.Get("/ai/admin/tools"+path, aiAdmission(4, 60, s.handleAITools))
	}
	for _, op := range []string{"draft", "clone", "test", "publish", "disable", "rollback"} {
		handle := s.handleAIAgentMutation(op)
		if op == "test" {
			handle = s.aiWork(handle)
		}
		admin.Post("/ai/admin/agents/{id}/"+op, aiAdmission(1, 30, handle))
	}
}

func agentID(id string) bool {
	if _, ok := contract.BuiltinAgent(id); ok {
		return true
	}
	v, err := uuid.Parse(id)
	return err == nil && v != uuid.Nil && id == v.String()
}

func agentPage(r *http.Request) (int64, int, int64, bool) {
	rev := int64(0)
	if raw := chi.URLParam(r, "revision"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v <= 0 || strconv.FormatInt(v, 10) != raw {
			return 0, 0, 0, false
		}
		rev = v
	}
	limit, offset := 25, int64(0)
	for k, list := range r.URL.Query() {
		if len(list) != 1 || rev != 0 {
			return 0, 0, 0, false
		}
		v, err := strconv.ParseInt(list[0], 10, 32)
		if err != nil || v < 0 {
			return 0, 0, 0, false
		}
		switch k {
		case "limit":
			limit = int(v)
		case "offset":
			offset = v
		default:
			return 0, 0, 0, false
		}
	}
	return rev, limit, offset, limit > 0 && limit <= 100 && offset <= 1_000_000
}

type catalogAgent struct {
	contract.AgentRevision
	Publication *contract.AgentRevision `json:"publication,omitempty"`
}

// Keep the administration head for staging and resolve only publications
// hidden by drafts. A concurrent disable or republish must not mix revisions.
func agentCatalog(ctx context.Context, store ai.AgentStore, heads []contract.AgentRevision) ([]catalogAgent, error) {
	out := make([]catalogAgent, len(heads))
	var ids []string
	byID := make(map[string]*catalogAgent)
	for i, head := range heads {
		out[i].AgentRevision = head
		if head.State == "draft" && head.ActiveRev > 0 {
			ids = append(ids, head.ID)
			byID[head.ID] = &out[i]
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	reader, ok := store.(interface {
		ActiveAgents(context.Context, []string) ([]contract.AgentRevision, error)
	})
	if !ok {
		return nil, errors.New("agent publications unavailable")
	}
	active, err := reader.ActiveAgents(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, a := range active {
		if head := byID[a.ID]; head != nil && a.State == "published" && a.Revision == a.ActiveRev &&
			a.Revision == head.ActiveRev && a.DisableEpoch == head.DisableEpoch {
			head.Publication = &a
		}
	}
	return out, nil
}

func (s *Server) handleAIAgentList(w http.ResponseWriter, r *http.Request) {
	if !s.aiAvailable(w) {
		return
	}
	if s.AI.Agents == nil || s.AI.Agents.Store == nil {
		aiUnavailable(w)
		return
	}
	id := chi.URLParam(r, "id")
	rev, limit, offset, ok := agentPage(r)
	if !ok || id != "" && !agentID(id) {
		httputil.WriteErrorWithReason(w, 400, "Invalid request", "invalid_request", nil)
		return
	}
	store := s.AI.Agents.Store
	var data any
	var err error
	if rev != 0 {
		data, err = store.Agent(r.Context(), id, rev)
	} else {
		var rows []contract.AgentRevision
		rows, err = store.Agents(r.Context(), id, limit, offset)
		if len(rows) == 0 && err == nil && offset == 0 && id != "" {
			err = contract.ErrAgentNotFound
		}
		data = rows
		if err == nil && id == "" {
			data, err = agentCatalog(r.Context(), store, rows)
		}
	}
	if errors.Is(err, contract.ErrAgentNotFound) {
		httputil.WriteErrorWithReason(w, 404, "AI agent revision not found", "agent_not_found", nil)
		return
	}
	if err != nil {
		aiUnavailable(w)
		return
	}
	httputil.WriteData(w, data)
}

func (s *Server) handleAITools(w http.ResponseWriter, r *http.Request) {
	if !s.aiAvailable(w) {
		return
	}
	if s.AI.Agents == nil {
		aiUnavailable(w)
		return
	}
	id := chi.URLParam(r, "id")
	rev, limit, offset, ok := agentPage(r)
	if !ok {
		httputil.WriteErrorWithReason(w, 400, "Invalid request", "invalid_request", nil)
		return
	}
	rows := []ai.Tool{}
	for _, tool := range s.AI.Agents.Tools {
		if id != "" && id != tool.ID {
			continue
		}
		if rev == 0 {
			rows = append(rows, tool)
		} else if tool.Version == rev {
			httputil.WriteData(w, tool)
			return
		}
	}
	if id != "" && len(rows) == 0 {
		httputil.WriteErrorWithReason(w, 404, "Tool revision not found", "tool_not_found", nil)
		return
	}
	start := min(int(offset), len(rows))
	httputil.WriteData(w, rows[start:min(start+limit, len(rows))])
}

type agentTestReceipt interface {
	ClaimAgentTest(context.Context, string, string, [32]byte) (count int, strict, replay bool, err error)
	CompleteAgentTest(context.Context, string, string, [32]byte, int, bool) error
}

type aiAgentRequest struct {
	OperationID contract.PolicyOperationID `json:"operationId"`
	ExpectedRev *int64                     `json:"expectedRev"`
	Config      *contract.AgentConfig      `json:"config"`
	SourceID    string                     `json:"sourceId"`
	SourceRev   int64                      `json:"sourceRev"`
	Live        bool                       `json:"live"`
}

func (s *Server) handleAIAgentMutation(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req aiAgentRequest
		s.aiAudited(w, r, "agent."+op, &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
			if s.AI.Agents == nil || s.AI.Agents.Store == nil {
				return nil, contract.ErrDispatchUnavailable
			}
			id := chi.URLParam(r, "id")
			wantsConfig := op == "draft" || op == "publish" || op == "test"
			if !agentID(id) || req.OperationID == "" || req.ExpectedRev == nil || *req.ExpectedRev < 0 || r.URL.RawQuery != "" ||
				(req.Config != nil) != wantsConfig || req.Live && op != "test" || req.SourceID != "" && op != "clone" ||
				op != "clone" && op != "rollback" && req.SourceRev != 0 {
				return nil, errAIInvalid
			}
			expected := *req.ExpectedRev
			reg := *s.AI.Agents
			reg.ActorID = u.ID
			a := contract.AgentRevision{ID: id, OperationID: string(req.OperationID), SourceID: req.SourceID, SourceRev: req.SourceRev}
			if wantsConfig {
				a.Config = *req.Config
				if a.Config.ClusterID != e.ClusterID {
					return nil, contract.ErrDispatchDenied
				}
			}
			ctx := r.Context()
			e.AgentID = id
			// Revisions are immutable and SaveAgent compares the expected head.
			// Check the existing binding as well as any replacement config.
			// Seeds and drafts cloned from them start without a cluster.
			checkCluster := func(agent string, revision int64) error {
				row, err := reg.Store.Agent(ctx, agent, revision)
				if err != nil {
					return err
				}
				if row.Config.ClusterID != "" && row.Config.ClusterID != e.ClusterID {
					return contract.ErrDispatchDenied
				}
				return nil
			}
			if expected > 0 && op != "test" && op != "clone" {
				if err := checkCluster(id, expected); err != nil {
					return nil, err
				}
			}
			var saved contract.AgentRevision
			var err error
			switch op {
			case "draft":
				saved, err = reg.Draft(ctx, a, expected)
			case "publish":
				saved, err = reg.Publish(ctx, a, expected)
			case "disable":
				saved, err = reg.Disable(ctx, a, expected)
			case "clone":
				if expected != 0 || !agentID(req.SourceID) || req.SourceRev <= 0 {
					return nil, errAIInvalid
				}
				if err := checkCluster(req.SourceID, req.SourceRev); err != nil {
					return nil, err
				}
				saved, err = reg.Clone(ctx, a)
			case "rollback":
				a.SourceID = id
				if req.SourceRev <= 0 {
					return nil, errAIInvalid
				}
				if err := checkCluster(id, req.SourceRev); err != nil {
					return nil, err
				}
				saved, err = reg.Rollback(ctx, a, expected)
			case "test":
				receipts, ok := reg.Store.(agentTestReceipt)
				if !ok || u.SessionID == "" || !auth.IsAdmin(u) {
					return nil, contract.ErrDispatchDenied
				}
				// Bind the receipt to the authenticated tester and the complete request.
				// Only a digest and successful counts are retained. No transaction spans
				// a potentially slow Kubernetes API request.
				raw, err := json.Marshal([]any{u.ID, u.SessionID, u.KubernetesUsername, u.KubernetesGroups, id, req})
				if err != nil {
					return nil, errAIInvalid
				}
				fp := sha256.Sum256(raw)
				clear(raw)
				n, strict, replay, err := receipts.ClaimAgentTest(ctx, u.ID, a.OperationID, fp)
				if err != nil {
					return nil, err
				}
				if replay {
					return ai.AgentPreview{Config: a.Config, Live: req.Live, Level: 1, Strict: strict, CheckedTargets: n}, nil
				}
				a.Revision = expected + 1
				result, err := s.AI.TestAgent(ctx, u, a, req.Live)
				if err != nil {
					return nil, err
				}
				if err = receipts.CompleteAgentTest(ctx, u.ID, a.OperationID, fp, result.CheckedTargets, result.Strict); err != nil {
					return nil, err
				}
				return result, nil
			default:
				return nil, errAIInvalid
			}
			if err != nil {
				return nil, err
			}
			e.AgentRev = saved.Revision
			return saved, nil
		})
	}
}
