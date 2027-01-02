package server

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
	"github.com/kubecenter/kubecenter/pkg/api"
	"k8s.io/client-go/rest"
)

type ManagedHub interface {
	Ready(context.Context, access.Target, string) (*rest.Config, error)
}
type ManagedAccess struct {
	Policy *store.AccessStore
	Hub    ManagedHub
}
type accessActor struct {
	Principal string
	At        time.Time
	Admin     bool
}
type actorKey struct{}

func (s *Server) readRefresh(r *http.Request, token string, logout bool) (*auth.RefreshSession, error) {
	if s.Pilot != nil {
		return s.Pilot.Policy.ReadAccessSession(r.Context(), token, logout)
	}
	return s.Sessions.Rotate(token)
}

func (s *Server) managedActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := auth.UserFromContext(r.Context())
		if !ok || u.SessionID == "" {
			clusterRequestError(w, 401, "sign in again")
			return
		}
		id, admin, at, err := s.Pilot.Policy.AccessPrincipal(r.Context(), u)
		if err != nil {
			if errors.Is(err, auth.ErrSessionNotFound) {
				clusterRequestError(w, 401, "session ended")
			} else {
				clusterRequestError(w, 503, "session verification unavailable")
			}
			return
		}
		// Pilot administrators must be current local administrators. Provider
		// roles remain product claims and cannot grant access administration.
		current := *u
		if !admin {
			current.Roles = []string{"user"}
		}
		ctx := auth.ContextWithUser(r.Context(), &current)
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, actorKey{}, accessActor{id, at, admin})))
	})
}
func actorFor(r *http.Request) accessActor { return r.Context().Value(actorKey{}).(accessActor) }

func (s *Server) registerManagedRoutes(r chi.Router) {
	r.Group(func(m chi.Router) {
		m.Use(middleware.Auth(s.TokenValidator), middleware.CSRF, s.managedActor)
		m.Get("/auth/me", func(w http.ResponseWriter, r *http.Request) {
			u, _ := auth.UserFromContext(r.Context())
			writeJSON(w, 200, api.Response{Data: map[string]any{"user": u, "rbac": nil, "scope": u.Scope, "managedAccess": true}})
		})
		m.Get("/auth/stepup", s.handleStepUpStatus)
		m.Delete("/auth/stepup", s.handleStepUpEnd)
		m.Post("/auth/stepup/password", s.handleStepUpPassword)
		m.Post("/auth/stepup/oidc/start", s.handleStepUpOIDCStart)
		m.Get("/auth/me/passkeys", s.handleListMyPasskeys)
		if s.Passkeys != nil {
			m.With(s.requirePasskeyHostname).Post("/auth/stepup/passkey/begin", s.handleStepUpPasskeyBegin)
			m.With(s.requirePasskeyHostname).Post("/auth/stepup/passkey/finish", s.handleStepUpPasskeyFinish)
			m.With(s.requirePasskeyHostname, s.requireStepUp).Post("/auth/me/passkeys/begin", s.handleAddPasskeyBegin)
			m.With(s.requirePasskeyHostname, s.requireStepUp).Post("/auth/me/passkeys/finish", s.handleAddPasskeyFinish)
			m.With(s.requirePasskeyHostname).Get("/auth/me/passkeys/accepted", s.handleAcceptedPasskeys)
			m.Patch("/auth/me/passkeys/{id}", s.handleRenamePasskey)
			m.With(s.requireStepUp).Delete("/auth/me/passkeys/{id}", s.handleRemovePasskey)
		}
		m.Get("/access/targets", s.managedTargets)
		m.Route("/access/targets/{targetID}", func(t chi.Router) {
			t.Get("/permissions", s.managedPermissions)
			t.Get("/namespaces/{namespace}/{resource}", s.managedResource)
			t.Get("/namespaces/{namespace}/{resource}/{name}", s.managedResource)
			t.With(s.requireStepUp).Put("/namespaces/{namespace}/{resource}/{name}/scale", s.managedResource)
		})
		m.Group(func(a chi.Router) {
			a.Use(middleware.RequireAdmin)
			a.Get("/users", s.handleListUsers)
			a.With(s.requireStepUp, middleware.RateLimit(s.RateLimiter)).Post("/users", s.handleCreateUser)
			a.With(s.requireStepUp).Put("/users/{id}/password", s.handleUpdateUserPassword)
			if s.Passkeys != nil {
				a.With(s.requireStepUp).Post("/users/{id}/enrollment-link", s.handleIssueEnrollmentLink)
			}
			a.Get("/admin/access/{section}", s.managedInventory)
			a.With(s.requireStepUp).Post("/admin/access/preview", s.managedPreview)
			a.With(s.requireStepUp).Post("/admin/access/commit", s.managedCommit)
			a.With(s.requireStepUp).Post("/admin/access/targets", s.handleCreatePendingTarget)
			a.With(s.requireStepUp).Delete("/admin/access/targets/{clusterID}", s.handleCancelPendingTarget)
		})
	})
}

func managedErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, access.ErrCapacity):
		clusterRequestError(w, 422, "target capacity exceeded: up to 64 grants per user, 256 active users and 256 grant groups")
	case errors.Is(err, store.ErrAccessActor):
		clusterRequestError(w, 403, "administrator required")
	case errors.Is(err, store.ErrAccessConflict), errors.Is(err, store.ErrAccessStale):
		clusterRequestError(w, 409, "access changed, review again")
	case errors.Is(err, auth.ErrLastAdmin):
		clusterRequestError(w, 409, "a local administrator must remain able to sign in")
	case errors.Is(err, access.ErrInvalidChange):
		clusterRequestError(w, 400, "invalid access change")
	default:
		clusterRequestError(w, 503, "access store unavailable")
	}
}

func (s *Server) managedPreview(w http.ResponseWriter, r *http.Request) {
	var c access.Change
	if !decodeClusterRequest(w, r, &c) {
		return
	}
	u, _ := auth.UserFromContext(r.Context())
	out, err := s.Pilot.Policy.PreviewShadow(r.Context(), u.ID, c)
	if err != nil {
		managedErr(w, err)
		return
	}
	writeJSON(w, 200, api.Response{Data: out})
}
func (s *Server) managedCommit(w http.ResponseWriter, r *http.Request) {
	var c struct {
		PreviewID string `json:"previewId"`
	}
	if !decodeClusterRequest(w, r, &c) {
		return
	}
	u, _ := auth.UserFromContext(r.Context())
	rev, err := s.Pilot.Policy.CommitShadow(r.Context(), u.ID, c.PreviewID, r.Header.Get("Idempotency-Key"))
	if err != nil {
		managedErr(w, err)
		return
	}
	writeJSON(w, 200, api.Response{Data: map[string]any{"revision": rev, "status": "pending"}})
}

func writeAccessPage[T any](w http.ResponseWriter, r *http.Request, snap access.Snapshot, items []T) {
	offset := 0
	if param := r.URL.Query().Get("offset"); param != "" {
		n, err := strconv.Atoi(param)
		if err != nil || n < 0 || n > len(items) {
			clusterRequestError(w, 400, "invalid page offset")
			return
		}
		offset = n
	}
	if offset > 0 && r.URL.Query().Get("revision") != strconv.FormatInt(snap.Revision, 10) {
		clusterRequestError(w, 409, "inventory changed, reload")
		return
	}
	end := min(offset+200, len(items))
	writeJSON(w, 200, api.Response{Data: map[string]any{"items": append([]T{}, items[offset:end]...), "total": len(items), "revision": snap.Revision, "installationId": snap.InstallationID}})
}
func (s *Server) managedInventory(w http.ResponseWriter, r *http.Request) {
	snap, err := s.Pilot.Policy.ShadowSnapshot(r.Context())
	if err != nil {
		managedErr(w, err)
		return
	}
	switch chi.URLParam(r, "section") {
	case "pending":
		rows, err := s.Pilot.Policy.PendingTargets(r.Context())
		if err != nil {
			managedErr(w, err)
			return
		}
		writeAccessPage(w, r, snap, rows)
	case "history":
		n := 0
		if raw := r.URL.Query().Get("offset"); raw != "" {
			n, err = strconv.Atoi(raw)
			if err != nil || n < 0 {
				clusterRequestError(w, 400, "invalid page offset")
				return
			}
		}
		if n > 0 && r.URL.Query().Get("revision") != strconv.FormatInt(snap.Revision, 10) {
			clusterRequestError(w, 409, "inventory changed, reload")
			return
		}
		items, count, err := s.Pilot.Policy.AccessHistory(r.Context(), snap.Revision, n)
		if err != nil {
			managedErr(w, err)
			return
		}
		writeJSON(w, 200, api.Response{Data: map[string]any{"items": items, "total": count, "revision": snap.Revision, "installationId": snap.InstallationID}})
	case "principals":
		for i := range snap.Principals {
			p := &snap.Principals[i]
			if p.Provider != "local" && p.DisplayName == p.Subject {
				p.DisplayName = p.ID
			}
			p.Subject = ""
			p.KubernetesUsername = ""
		}
		writeAccessPage(w, r, snap, snap.Principals)
	case "groups":
		writeAccessPage(w, r, snap, snap.Groups)
	case "memberships":
		writeAccessPage(w, r, snap, snap.Memberships)
	case "catalog":
		writeAccessPage(w, r, snap, snap.Catalog)
	case "grants":
		writeAccessPage(w, r, snap, snap.Grants)
	case "targets":
		type targetState struct {
			Target access.Target
			Status store.AccessStatus
		}
		rows := []targetState{}
		for _, t := range snap.Targets {
			status, err := s.Pilot.Policy.AccessStatus(r.Context(), t)
			if err != nil {
				managedErr(w, err)
				return
			}
			rows = append(rows, targetState{t, status})
		}
		writeAccessPage(w, r, snap, rows)
	default:
		clusterRequestError(w, 404, "unknown section")
	}
}
