package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// handleCreateUser creates a new local user with optional k8s identity. Admin only.
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	caller, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: 401, Message: "not authenticated"},
		})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var req struct {
		Username    string   `json:"username"`
		Password    string   `json:"password"`
		K8sUsername string   `json:"k8sUsername"`
		K8sGroups   []string `json:"k8sGroups"`
		Roles       []string `json:"roles"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid request body"},
		})
		return
	}

	// Validate username
	if req.Username == "" || len(req.Username) > maxUsernameLen || !validUsername.MatchString(req.Username) {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid username format"},
		})
		return
	}

	// While passkeys are available a new user never gets a password: they
	// are created without one and handed an enrollment link (R10). Otherwise
	// a password is required.
	passkeysOn := s.Passkeys != nil && s.Config.Auth.Passkeys.Available()
	switch {
	case passkeysOn && req.Password != "":
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "passkeys are available: create the user without a password and give them the enrollment link"},
		})
		return
	case !passkeysOn && (len(req.Password) < 8 || len(req.Password) > maxPasswordLen):
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "password must be 8-128 characters"},
		})
		return
	}

	// Validate k8sUsername: reject system: prefix
	k8sUser := req.K8sUsername
	if k8sUser == "" {
		k8sUser = req.Username
	}
	if strings.HasPrefix(k8sUser, "system:") {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "k8sUsername cannot start with 'system:' (reserved by Kubernetes)"},
		})
		return
	}
	if k8sUser == "" || len(k8sUser) > maxUsernameLen {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "k8sUsername must be 1-253 characters"},
		})
		return
	}

	// Validate k8sGroups: reject system: prefix (except system:authenticated), enforce bounds
	k8sGroups := req.K8sGroups
	if len(k8sGroups) == 0 {
		k8sGroups = []string{"system:authenticated"}
	}
	if len(k8sGroups) > 20 {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "too many groups (max 20)"},
		})
		return
	}
	for _, g := range k8sGroups {
		if len(g) > maxUsernameLen {
			writeJSON(w, http.StatusBadRequest, api.Response{
				Error: &api.APIError{Code: 400, Message: "group name too long (max 253 characters)"},
			})
			return
		}
		if strings.HasPrefix(g, "system:") && g != "system:authenticated" {
			writeJSON(w, http.StatusBadRequest, api.Response{
				Error: &api.APIError{Code: 400, Message: "group '" + g + "' cannot be assigned ('system:' prefix is reserved by Kubernetes)"},
			})
			return
		}
	}

	// Validate roles against allowlist
	validRoles := map[string]bool{"admin": true, "viewer": true}
	roles := req.Roles
	if roles == nil {
		roles = []string{}
	}
	if len(roles) > 10 {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "too many roles (max 10)"},
		})
		return
	}
	for _, role := range roles {
		if !validRoles[role] {
			writeJSON(w, http.StatusBadRequest, api.Response{
				Error: &api.APIError{Code: 400, Message: "invalid role: " + role + " (allowed: admin, viewer)"},
			})
			return
		}
	}

	opts := &auth.CreateUserOpts{
		K8sUsername: k8sUser,
		K8sGroups:   k8sGroups,
	}

	var user *auth.User
	var err error
	if passkeysOn {
		user, err = s.LocalAuth.CreateUserWithoutPassword(r.Context(), req.Username, roles, opts)
	} else {
		user, err = s.LocalAuth.CreateUser(r.Context(), req.Username, req.Password, roles, opts)
	}
	if err != nil {
		if errors.Is(err, auth.ErrDuplicateUser) {
			writeJSON(w, http.StatusConflict, api.Response{
				Error: &api.APIError{Code: 409, Message: "username already exists"},
			})
			return
		}
		s.Logger.Error("failed to create user", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to create user"},
		})
		return
	}

	entry := s.newAuditEntry(r, caller.Username, audit.ActionCreate, audit.ResultSuccess)
	entry.ResourceKind = "User"
	entry.ResourceName = user.Username
	entry.Detail = "k8sUsername=" + user.KubernetesUsername + " k8sGroups=" + strings.Join(user.KubernetesGroups, ",")
	if passkeysOn {
		entry.Detail += "; no password, awaiting passkey enrollment"
	}
	s.AuditLogger.Log(r.Context(), entry)

	data := map[string]any{
		"id":          user.ID,
		"username":    user.Username,
		"k8sUsername": user.KubernetesUsername,
		"k8sGroups":   user.KubernetesGroups,
		"roles":       user.Roles,
	}
	if passkeysOn {
		link, err := s.issueEnrollmentLink(r, caller, user.ID)
		if err != nil {
			// The account exists; an admin issues its link from the user list.
			s.Logger.Error("issuing a new user's enrollment link", "error", err)
			writeJSON(w, http.StatusInternalServerError, api.Response{
				Error: &api.APIError{Code: 500, Message: "the user was created, but issuing their enrollment link failed; issue a new link for them"},
			})
			return
		}
		data["enrollmentLink"] = link
		w.Header().Set("Cache-Control", "no-store")
	}
	writeJSON(w, http.StatusCreated, api.Response{Data: data})
}

// handleListUsers returns all local users. Admin only.
func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.LocalAuth.Store().List(r.Context())
	if err != nil {
		s.Logger.Error("failed to list users", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to list users"},
		})
		return
	}

	writeJSON(w, http.StatusOK, api.Response{
		Data:     users,
		Metadata: &api.Metadata{Total: len(users)},
	})
}

// handleDeleteUser deletes a local user by ID. Admin only.
// Guards: cannot delete yourself, cannot delete the last admin.
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	caller, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: 401, Message: "not authenticated"},
		})
		return
	}

	id := chi.URLParam(r, "id")

	// Guard: no self-deletion
	if caller.ID == id {
		writeJSON(w, http.StatusConflict, api.Response{
			Error: &api.APIError{Code: 409, Message: auth.ErrSelfDelete.Error()},
		})
		return
	}

	// Guard: no deleting the last admin.
	// NOTE: This list-then-delete is not transactional. Under concurrent admin
	// sessions, a TOCTOU race could allow deleting the last admin. Acceptable
	// for current single-admin usage; use SELECT ... FOR UPDATE if this becomes
	// a concern (see CreateFirstUser in store/users.go for the pattern).
	users, err := s.LocalAuth.Store().List(r.Context())
	if err != nil {
		s.Logger.Error("failed to list users for admin guard", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to check admin count"},
		})
		return
	}
	adminCount := 0
	isTargetAdmin := false
	for _, u := range users {
		for _, role := range u.Roles {
			if role == "admin" {
				adminCount++
				if u.ID == id {
					isTargetAdmin = true
				}
				break
			}
		}
	}
	if isTargetAdmin && adminCount <= 1 {
		writeJSON(w, http.StatusConflict, api.Response{
			Error: &api.APIError{Code: 409, Message: auth.ErrLastAdmin.Error()},
		})
		return
	}

	// The deleted account's tokens stop on its next request, not when its
	// cached session epoch runs out (passkey plan KTD6).
	defer s.TokenValidator.InvalidateEpoch(id)
	if err := s.LocalAuth.Store().Delete(r.Context(), id); err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			writeJSON(w, http.StatusNotFound, api.Response{
				Error: &api.APIError{Code: 404, Message: "user not found"},
			})
			return
		}
		s.Logger.Error("failed to delete user", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to delete user"},
		})
		return
	}

	// The user is gone, so any step-up window they hold must end with them.
	// A failure here does not undo the delete: the windows expire on their
	// own within auth.StepUpWindow.
	if err := s.StepUpGrants.RevokeSubject(r.Context(), id); err != nil {
		s.Logger.Error("ending deleted user's step-up windows", "error", err)
	}

	entry := s.newAuditEntry(r, caller.Username, audit.ActionDelete, audit.ResultSuccess)
	entry.ResourceKind = "User"
	entry.ResourceName = id
	s.AuditLogger.Log(r.Context(), entry)

	w.WriteHeader(http.StatusNoContent)
}

// handleUpdateUserPassword changes a local user's password. Admin only.
func (s *Server) handleUpdateUserPassword(w http.ResponseWriter, r *http.Request) {
	caller, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: 401, Message: "not authenticated"},
		})
		return
	}

	id := chi.URLParam(r, "id")

	r.Body = http.MaxBytesReader(w, r.Body, 1024) // 1 KB — generous for a password change
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid request body"},
		})
		return
	}

	// While passkeys are available an account with passkeys is recovered with
	// an enrollment link, never a password (R16). Once they are unavailable
	// its passkeys cannot be used, so the reset removes them and restores
	// password sign-in (R15).
	removedPasskeys := 0
	var err error
	// Removing passkeys bumps the session epoch; drop the cached one so the
	// account's older sessions stop on their next request.
	defer s.TokenValidator.InvalidateEpoch(id)
	if s.Config.Auth.Passkeys.Available() {
		err = s.LocalAuth.UpdatePassword(r.Context(), id, req.Password)
	} else {
		removedPasskeys, err = s.LocalAuth.ResetPasswordRemovingPasskeys(r.Context(), id, req.Password)
	}
	if err != nil {
		if errors.Is(err, auth.ErrPasswordInvalid) {
			writeJSON(w, http.StatusBadRequest, api.Response{
				Error: &api.APIError{Code: 400, Message: err.Error()},
			})
			return
		}
		if errors.Is(err, auth.ErrHasPasskeys) {
			writeJSON(w, http.StatusConflict, api.Response{
				Error: &api.APIError{Code: 409, Message: err.Error()},
			})
			return
		}
		if errors.Is(err, auth.ErrUserNotFound) {
			writeJSON(w, http.StatusNotFound, api.Response{
				Error: &api.APIError{Code: 404, Message: "user not found"},
			})
			return
		}
		s.Logger.Error("failed to update password", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to update password"},
		})
		return
	}

	entry := s.newAuditEntry(r, caller.Username, audit.ActionUpdate, audit.ResultSuccess)
	entry.ResourceKind = "User"
	entry.ResourceName = id
	if removedPasskeys > 0 {
		entry.Detail = fmt.Sprintf("password reset while passkeys are unavailable; removed %d passkey(s)", removedPasskeys)
	}
	s.AuditLogger.Log(r.Context(), entry)

	writeJSON(w, http.StatusOK, api.Response{
		Data: map[string]string{"message": "password updated"},
	})
}
