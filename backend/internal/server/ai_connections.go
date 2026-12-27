package server

import (
	"net/http"
	"strings"
	"unicode"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
)

// Use distinct wire types so even null or false administrator fields are
// rejected on the personal route. Ownership always comes from the session.
type connectionWrite struct {
	OperationID contract.PolicyOperationID `json:"operationId"`
	Revision    int64                      `json:"revision"`
	Credential  string                     `json:"credential"`
}

type sharedConnectionWrite struct {
	connectionWrite
	Kind          string `json:"kind"`
	Endpoint      string `json:"endpoint"`
	TrustRef      string `json:"trustRef"`
	AllowPersonal bool   `json:"allowPersonal"`
}

type personalConnectionWrite struct {
	connectionWrite
	TemplateID  string `json:"templateId"`
	TemplateRev int64  `json:"templateRev"`
}

// Explicit allowlist. A template visible to a personal user omits even
// the presence of an administrator credential.
type connectionView struct {
	Owned         *bool  `json:"owned,omitempty"`
	ID            string `json:"id"`
	Revision      int64  `json:"revision"`
	Shared        bool   `json:"shared"`
	Kind          string `json:"kind,omitempty"`
	Endpoint      string `json:"endpoint,omitempty"`
	TrustRef      string `json:"trustRef,omitempty"`
	AllowPersonal bool   `json:"allowPersonal,omitempty"`
	TemplateID    string `json:"templateId,omitempty"`
	TemplateRev   int64  `json:"templateRev,omitempty"`
	HasCredential *bool  `json:"hasCredential,omitempty"`
}

func maskedConnection(c contract.Connection, template bool) connectionView {
	v := connectionView{
		ID: c.ID, Revision: c.Revision, Shared: c.Shared,
		Kind: c.Kind, Endpoint: c.Endpoint, TrustRef: c.TrustRef,
		AllowPersonal: c.AllowPersonal, TemplateID: c.TemplateID, TemplateRev: c.TemplateRev,
	}
	if !template {
		v.HasCredential = &c.HasCredential
	}
	return v
}

func validConnectionID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id != uuid.Nil && id.String() == raw
}

func (s *Server) registerAIConnections(ar chi.Router, path string, shared bool) {
	handle := func(w http.ResponseWriter, r *http.Request) { s.handleAIConnections(w, r, shared) }
	ar.Get(path, aiAdmission(4, 60, handle))
	ar.Post(path, aiAdmission(1, 30, handle))
	ar.Put(path+"/{id}", aiAdmission(1, 30, handle))
	ar.Delete(path+"/{id}", aiAdmission(1, 30, handle))
}

// Recheck current installation policy even if the template predates it.
func (s *Server) approvedAITemplate(c contract.Connection) bool {
	if !c.Shared || !c.AllowPersonal || c.Revoked {
		return false
	}
	normalized, err := s.AI.Router.Prepare(c)
	return err == nil && normalized == c
}

func (s *Server) listAIConnections(w http.ResponseWriter, r *http.Request, shared bool) {
	u, ok := httputil.RequireUser(w, r)
	if !ok || !s.aiAvailable(w) {
		return
	}
	if s.AI.Router == nil || s.AI.Router.Store == nil {
		aiUnavailable(w)
		return
	}
	store := s.AI.Router.Store
	rows, err := store.Connections(r.Context(), u.ID, shared)
	if err != nil {
		aiUnavailable(w)
		return
	}
	views := make([]connectionView, 0, len(rows))
	for _, c := range rows {
		if c.Shared == shared && !c.Revoked && (shared || c.OwnerID == u.ID) {
			v := maskedConnection(c, false)
			if shared {
				v.Owned = new(c.OwnerID == u.ID)
			}
			views = append(views, v)
		}
	}
	if !shared {
		templates, err := store.Connections(r.Context(), u.ID, true)
		if err != nil {
			aiUnavailable(w)
			return
		}
		for _, c := range templates {
			if s.approvedAITemplate(c) {
				views = append(views, maskedConnection(c, true))
			}
		}
	}
	httputil.WriteData(w, views)
}

func (s *Server) handleAIConnections(w http.ResponseWriter, r *http.Request, shared bool) {
	if r.Method == http.MethodGet {
		s.listAIConnections(w, r, shared)
		return
	}
	id := chi.URLParam(r, "id")
	ctx := r.Context()
	if r.Method == http.MethodDelete {
		var req struct {
			Revision int64 `json:"revision"`
		}
		s.aiAudited(w, r, "connection.revoke", &req, func(u *auth.User, e *contract.AuditEntry) (any, error) {
			if !validConnectionID(id) || req.Revision <= 0 {
				return nil, errAIInvalid
			}
			if s.AI.Router == nil || s.AI.Router.Store == nil {
				return nil, errAIConnectionsUnavailable
			}
			if err := s.AI.Router.Store.RevokeConnection(ctx, u.ID, shared, id, req.Revision); err != nil {
				return nil, err
			}
			e.RouteID, e.RouteRev = id, req.Revision
			return map[string]bool{"revoked": true}, nil
		})
		return
	}

	action := "connection.create"
	if r.Method == http.MethodPut {
		action = "connection.update"
	}
	var admin sharedConnectionWrite
	var personal personalConnectionWrite
	var body any = &personal
	common := &personal.connectionWrite
	if shared {
		body, common = &admin, &admin.connectionWrite
	}
	s.aiAudited(w, r, action, body, func(u *auth.User, e *contract.AuditEntry) (any, error) {
		if r.Method == http.MethodPut {
			if !validConnectionID(id) || common.Revision <= 0 {
				return nil, errAIInvalid
			}
		} else if common.Revision != 0 {
			return nil, errAIInvalid
		}
		key := common.Credential
		if len(key) > 16<<10 || strings.TrimSpace(key) != key || strings.IndexFunc(key, unicode.IsControl) >= 0 {
			return nil, errAIInvalid
		}
		router := s.AI.Router
		if router == nil || router.Store == nil {
			return nil, errAIConnectionsUnavailable
		}
		c := contract.Connection{ID: id, Revision: common.Revision, Shared: shared, OperationID: e.OperationID}
		if shared {
			c.Kind, c.Endpoint, c.TrustRef, c.AllowPersonal = admin.Kind, admin.Endpoint, admin.TrustRef, admin.AllowPersonal
			var err error
			c, err = router.Prepare(c)
			if err != nil {
				return nil, err
			}
		} else {
			if key == "" || !validConnectionID(personal.TemplateID) || personal.TemplateRev <= 0 {
				return nil, errAIInvalid
			}
			c.LocalOwner = u.Provider == "local"
			// Check visibility before revision so hidden templates are indistinguishable from absent ones.
			templates, err := router.Store.Connections(ctx, u.ID, true)
			if err != nil {
				return nil, err
			}
			for _, template := range templates {
				if template.ID == personal.TemplateID && s.approvedAITemplate(template) {
					if template.Revision != personal.TemplateRev {
						return nil, contract.ErrConflict
					}
					c.TemplateID, c.TemplateRev = template.ID, template.Revision
					break
				}
			}
			if c.TemplateID == "" {
				return nil, contract.ErrConnectionNotFound
			}
		}
		// The store rechecks template approval and revision atomically with the write.
		// Full replacement. An omitted shared key clears any existing key.
		credential := []byte(key)
		defer clear(credential)
		saved, err := router.Store.SaveConnection(ctx, u.ID, c, credential)
		if err != nil {
			return nil, err
		}
		e.RouteID, e.RouteRev = saved.ID, saved.Revision
		v := maskedConnection(saved, false)
		if shared {
			v.Owned = new(saved.OwnerID == u.ID)
		}
		return v, nil
	})
}
