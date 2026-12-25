package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

func (s *Server) registerAIKnowledge(ar chi.Router) {
	const memory = "/ai/memory"
	const shares = "/ai/investigations/{id}/shares"
	ar.Get(memory, aiAdmission(1, 5, s.handleKnowledge("list")))
	ar.Get(memory+"/owned", aiAdmission(1, 5, s.handleKnowledge("owned")))
	ar.Post(memory+"/search", aiAdmission(1, 5, s.handleKnowledge("search")))
	ar.Get(memory+"/{item}", aiAdmission(4, 16, s.handleKnowledge("inspect")))
	ar.Get(memory+"/{item}/export", aiAdmission(1, 5, s.handleKnowledge("export")))
	ar.Post(memory, aiAdmission(1, 5, s.aiWork(s.handleKnowledge("save"))))
	ar.Patch(memory+"/{item}", aiAdmission(1, 5, s.aiWork(s.handleKnowledge("correct"))))
	ar.Delete(memory+"/{item}", aiAdmission(1, 5, s.handleKnowledge("forget")))
	ar.Post(shares, aiAdmission(1, 5, s.aiWork(s.handleKnowledge("invite"))))
	ar.Patch(shares+"/{item}", aiAdmission(1, 5, s.aiWork(s.handleKnowledge("updateShare"))))
	ar.Delete(shares+"/{item}", aiAdmission(1, 5, s.handleKnowledge("revoke")))
	ar.Get(shares+"/{item}/events", aiAdmission(4, 16, s.handleKnowledge("resume")))
	const team = "/ai/investigations/{id}"
	ar.Get(team+"/timeline", aiAdmission(4, 16, s.handleKnowledge("timeline")))
	ar.Post(team+"/annotations", aiAdmission(1, 5, s.aiWork(s.handleKnowledge("annotate"))))
	ar.Post(team+"/exports", aiAdmission(1, 5, s.handleKnowledge("report")))
}

// Check the sign-in family before doing work and again after the durable
// audit outcome, which can block even after the last authorization check.
func (s *Server) knowledgeSession(u *auth.User) bool {
	if s.Sessions == nil || u.ID == "" || u.SessionID == "" || u.Scope != "" {
		return false
	}
	row := aiLiveSession(s.Sessions, u.ID, u.SessionID)
	return row.UserID == u.ID && row.Provider == u.Provider && row.SessionEpoch == u.SessionEpoch
}

func (s *Server) handleKnowledge(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		u, ok := httputil.RequireUser(w, r)
		if !ok || !s.aiAvailable(w) {
			return
		}
		cluster := middleware.ClusterIDFromContext(r.Context())
		if !validAIClusterID(cluster) {
			httputil.WriteErrorWithReason(w, 400, "Invalid cluster", "invalid_request", nil)
			return
		}
		if s.AI.Investigations == nil {
			aiUnavailable(w)
			return
		}
		k := s.AI.Investigations.Knowledge(cluster)
		if k == nil {
			aiUnavailable(w)
			return
		}
		s.serveKnowledge(w, r, u, k, op)
	}
}

// knowledgeWrite is local to one request. Attempts and unsuccessful outcomes
// use RunAudited normally. A publication records success in the transaction
// that makes it visible, even if the client disconnects before receiving it.
type knowledgeWrite struct {
	knowledge.Store
	audit     ai.Recorder
	attempt   contract.AuditEntry
	published bool
}

func (p *knowledgeWrite) Record(ctx context.Context, e contract.AuditEntry) error {
	if p.audit == nil {
		return ai.ErrAuditUnavailable
	}
	if e.Phase == "attempt" {
		p.attempt = e
	} else if p.published {
		return nil
	}
	return p.audit.Record(ctx, e)
}

func (p *knowledgeWrite) PutKnowledge(ctx context.Context, m knowledge.Memory) (knowledge.Memory, error) {
	pub, ok := p.Store.(knowledge.Publisher)
	if !ok {
		return knowledge.Memory{}, ai.ErrAuditUnavailable
	}
	e := p.attempt
	if m.Revision == 0 {
		m.ID = e.OperationID
	}
	e.Target = m.ID + "/" + strconv.FormatInt(m.Revision+1, 10)
	e.Phase, e.Verdict, e.Outcome = "outcome", "allow", "success"
	saved, err := pub.PublishKnowledge(ctx, m, e, p.audit)
	p.published = err == nil
	return saved, err
}

// Bind a browser-generated nonce to the account and cluster. Reject expired
// keys well before a successful operation can disappear from the audit log.
func knowledgeOperation(r *http.Request, actor, cluster string) string {
	keys := r.Header.Values("Idempotency-Key")
	if len(keys) != 1 {
		return ""
	}
	stamp, nonce, ok := strings.Cut(keys[0], ".")
	if !ok || len(stamp) != 13 || len(nonce) != 36 {
		return ""
	}
	ms, err := strconv.ParseInt(stamp, 10, 64)
	id, parseErr := uuid.Parse(nonce)
	age := time.Since(time.UnixMilli(ms))
	if err != nil || parseErr != nil || id.Version() != 4 || id.String() != nonce || age > time.Hour || age < -time.Minute {
		return ""
	}
	return uuid.NewHash(sha256.New(), uuid.NameSpaceURL, []byte("knowledge\x00"+actor+"\x00"+cluster+"\x00"+keys[0]), 8).String()
}

func (s *Server) serveKnowledge(w http.ResponseWriter, r *http.Request, u *auth.User, k *knowledge.Knowledge, op string) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	action := "knowledge.read"
	switch op {
	case "save", "correct", "forget", "invite", "updateShare", "revoke", "annotate":
		action = "knowledge.write"
	}
	var data any
	entry := contract.AuditEntry{ActorID: u.ID, ClusterID: k.Cluster, Action: action}
	if op == "annotate" || op == "report" || op == "timeline" {
		entry.Tool = op
	}
	var recorder ai.Recorder = s.AI.Audit
	if op == "save" || op == "invite" || op == "correct" || op == "updateShare" || op == "annotate" {
		if op == "save" || op == "invite" {
			entry.OperationID = knowledgeOperation(r, u.ID, k.Cluster)
		}
		p := &knowledgeWrite{Store: k.Store, audit: recorder}
		local := *k
		local.Store, recorder = p, p
		k = &local
	}
	err := ai.RunAudited(r.Context(), recorder, entry, func(e *contract.AuditEntry) error {
		if !s.knowledgeSession(u) {
			return contract.ErrNoJob
		}
		var err error
		data, err = knowledgeRequest(w, r, k, u, op, entry.OperationID)
		if err == nil {
			e.Verdict = "allow"
			if timeline, ok := data.(knowledge.Timeline); ok {
				e.Target = timeline.Share.ID + "/" + strconv.FormatInt(timeline.Share.Revision, 10)
			}
			// Trace corrections without retaining replaced text in the audit log.
			if action == "knowledge.write" && op != "annotate" {
				e.Target = chi.URLParam(r, "item")
				if saved, ok := data.(knowledge.Memory); ok {
					e.Target = saved.ID + "/" + strconv.FormatInt(saved.Revision, 10)
				}
			}
		} else if errors.Is(err, contract.ErrNoJob) || errors.Is(err, contract.ErrDispatchDenied) {
			e.Verdict, e.Outcome = "deny", "denied"
		}
		return err
	})
	// Revocation, expiry or a correction may have won while the audit
	// outcome was being recorded. Never deliver a stale revision.
	if err == nil {
		switch v := data.(type) {
		case knowledge.Timeline:
			if !k.StillVisible(r.Context(), u, v.Share) {
				err = contract.ErrNoJob
			}
		case shareSnapshot:
			if !k.StillVisible(r.Context(), u, v.item) {
				err = contract.ErrNoJob
			}
		case knowledge.Memory:
			if !k.StillVisible(r.Context(), u, v) {
				err = contract.ErrNoJob
			}
		case []knowledge.Memory:
			data, err = k.Visible(r.Context(), u, v)
		}
	}
	if err == nil && !s.knowledgeSession(u) {
		err = contract.ErrNoJob
	}
	switch {
	case store.IsAIContentQuota(err):
		httputil.WriteErrorWithReason(w, 507, "AI retained content limit reached", "ai_content_quota", nil)
	case errors.Is(err, contract.ErrInvalidJob):
		httputil.WriteErrorWithReason(w, 400, "Invalid memory request", "invalid_request", nil)
	case errors.Is(err, contract.ErrNoJob), errors.Is(err, contract.ErrDispatchDenied):
		httputil.WriteErrorWithReason(w, 404, "Item unavailable. Regenerate using accessible evidence.", "not_found", nil)
	case errors.Is(err, contract.ErrConflict):
		httputil.WriteErrorWithReason(w, 409, "Reload the current revision", "conflict", nil)
	case err != nil:
		aiUnavailable(w)
	case op == "resume":
		writeShareSnapshot(w, data.(shareSnapshot))
	default:
		httputil.WriteData(w, data)
	}
}

func knowledgeRequest(w http.ResponseWriter, r *http.Request, k *knowledge.Knowledge, u *auth.User, op, operation string) (any, error) {
	ctx := r.Context()
	item, investigation := chi.URLParam(r, "item"), chi.URLParam(r, "id")
	if item != "" && !validConnectionID(item) || investigation != "" && !validConnectionID(investigation) {
		return nil, contract.ErrInvalidJob
	}
	if op != "resume" && op != "owned" && op != "timeline" && r.URL.RawQuery != "" || r.Method == http.MethodGet && r.ContentLength != 0 {
		return nil, contract.ErrInvalidJob
	}
	switch op {
	case "timeline":
		share := r.URL.Query().Get("share")
		if !validConnectionID(share) || r.URL.RawQuery != "share="+share {
			return nil, contract.ErrInvalidJob
		}
		return k.Team(ctx, u, investigation, share, 0)
	case "annotate":
		var in struct {
			ShareID  string `json:"shareId"`
			Revision int64  `json:"revision"`
			Content  string `json:"content"`
		}
		if !decodeAI(w, r, &in) || !validConnectionID(in.ShareID) || in.Revision < 1 {
			return nil, contract.ErrInvalidJob
		}
		return k.Annotate(ctx, u, investigation, in.ShareID, in.Revision, in.Content)
	case "report":
		var in struct {
			ShareID  string `json:"shareId"`
			Revision int64  `json:"revision"`
		}
		if !decodeAI(w, r, &in) || !validConnectionID(in.ShareID) || in.Revision < 1 {
			return nil, contract.ErrInvalidJob
		}
		t, err := k.Team(ctx, u, investigation, in.ShareID, in.Revision)
		if err != nil {
			return nil, err
		}
		t.Report = t.ReviewedReport()
		return t, nil
	case "owned":
		after := r.URL.Query().Get("after")
		if r.URL.RawQuery != "" && (r.URL.RawQuery != "after="+after || !validConnectionID(after)) {
			return nil, contract.ErrInvalidJob
		}
		return k.Owned(ctx, u, after)
	case "list":
		return k.SearchPage(ctx, u, "", 0)
	case "search":
		var body struct {
			Query *string `json:"query"`
			Page  uint16  `json:"page"`
		}
		if !decodeAI(w, r, &body) || body.Query == nil || len(*body.Query) > 256 {
			return nil, contract.ErrInvalidJob
		}
		query := *body.Query
		if strings.TrimSpace(query) == "" && (query != "" || body.Page == 0) {
			return nil, contract.ErrInvalidJob
		}
		return k.SearchPage(ctx, u, query, body.Page)
	case "inspect":
		return k.Read(ctx, u, item)
	case "export":
		return k.Export(ctx, u, item)
	case "resume":
		return resumeShare(r, k, u, investigation, item)
	case "forget", "revoke":
		var body struct {
			Revision int64 `json:"revision"`
		}
		if !decodeAI(w, r, &body) || body.Revision < 1 {
			return nil, contract.ErrInvalidJob
		}
		return map[string]string{"id": item}, k.ForgetBound(ctx, u, item, body.Revision, investigation)
	case "save", "correct", "invite", "updateShare":
		var in knowledge.Input
		if op == "invite" || op == "updateShare" {
			// The route fixes both the kind and the entire set of source IDs.
			var share struct {
				Content   string             `json:"content"`
				Audience  knowledge.Audience `json:"audience"`
				ExpiresAt time.Time          `json:"expiresAt"`
				Revision  int64              `json:"revision"`
			}
			if !decodeAI(w, r, &share) {
				return nil, contract.ErrInvalidJob
			}
			in = knowledge.Input{Kind: "share", SourceIDs: []string{investigation}, Content: share.Content, Audience: share.Audience, ExpiresAt: share.ExpiresAt, Revision: share.Revision}
		} else if !decodeAI(w, r, &in) || in.Kind == "share" {
			return nil, contract.ErrInvalidJob
		}
		if item == "" && in.Revision != 0 || item != "" && in.Revision < 1 {
			return nil, contract.ErrInvalidJob
		}
		if item == "" && operation == "" && (len(r.Header.Values("Idempotency-Key")) != 0 || len(in.Audience.Users)+len(in.Audience.Groups) != 0) {
			return nil, contract.ErrInvalidJob
		}
		if operation != "" {
			// Reauthorize before returning any prior result. A changed request
			// or a later correction must never be treated as an update.
			prior, err := k.Read(ctx, u, operation)
			if err == nil {
				if !prior.MatchesCreate(u.ID, in) {
					return nil, contract.ErrConflict
				}
				return prior, nil
			}
			if !errors.Is(err, contract.ErrNoJob) {
				return nil, err
			}
		}
		return k.Save(ctx, u, item, in)
	default:
		return nil, contract.ErrInvalidJob
	}
}
