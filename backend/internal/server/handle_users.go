package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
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
	passkeysOn, readErr := s.passkeysOn(r.Context())
	if readErr != nil {
		s.writePasskeysUnreadable(w, readErr)
		return
	}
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
	// Until the operator reviews existing grants, preserve the historical
	// default. Once reviewed, leave empty groups to the local provider so
	// password and passkey accounts inherit the first account's mapping.
	if len(k8sGroups) == 0 && (s.Config == nil || !s.Config.Auth.LocalUserGroupReviewed) {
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
		if s.Pilot != nil && role == "admin" {
			clusterRequestError(w, http.StatusBadRequest, "create a member first, then review administrator access in Directory")
			return
		}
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
		link, err := s.issueEnrollmentLink(r, caller, user.ID, true)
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

// PasskeyAccountSource reads every account's passkeys at once (passkey
// plan U16, R3); *store.PasskeyStore implements it.
type PasskeyAccountSource interface {
	PasskeyUsage(ctx context.Context) (map[string]auth.PasskeyUsage, error)
	PasskeyInventory(ctx context.Context) (auth.PasskeyInventory, error)
}

// listedUser is a local account as the user list shows it: the stored
// record, its sign-in method (KTD4) and its passkey usage. The three
// passkey fields are absent when that usage could not be read.
type listedUser struct {
	auth.UserRecord
	SignInMethod      auth.SignInMethod `json:"signInMethod,omitempty"`
	PasskeyCount      *int              `json:"passkeyCount,omitempty"`
	PasskeyLastUsedAt *time.Time        `json:"passkeyLastUsedAt,omitempty"`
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

	usage := s.passkeyUsage(r.Context())
	listed := make([]listedUser, len(users))
	for i, u := range users {
		listed[i] = listedUser{UserRecord: u}
		if usage == nil {
			continue
		}
		pk := usage[u.ID]
		listed[i].SignInMethod = auth.DeriveSignInMethod(u.PasswordPHC != nil, pk.Count)
		listed[i].PasskeyCount = &pk.Count
		listed[i].PasskeyLastUsedAt = pk.LastUsedAt
	}
	if s.Pilot != nil {
		// The public provider list deliberately falls back to password sign-in
		// on a settings outage. Account creation needs an authoritative answer.
		available, err := s.passkeysOn(r.Context())
		if err != nil {
			s.writePasskeysUnreadable(w, err)
			return
		}
		if available && usage == nil {
			clusterRequestError(w, http.StatusServiceUnavailable, "could not check pending enrollments")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, struct {
			Data     []listedUser          `json:"data"`
			Metadata authProvidersMetadata `json:"metadata"`
		}{listed, authProvidersMetadata{Total: len(listed), PasskeysAvailable: available}})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{
		Data:     listed,
		Metadata: &api.Metadata{Total: len(listed)},
	})
}

// passkeyUsage reads every account's passkey usage for the user list. It
// returns nil when there is no source or the read failed, and the list
// then goes out without sign-in methods rather than not at all.
func (s *Server) passkeyUsage(ctx context.Context) map[string]auth.PasskeyUsage {
	if s.PasskeyAccounts == nil {
		return nil
	}
	usage, err := s.PasskeyAccounts.PasskeyUsage(ctx)
	if err != nil {
		s.Logger.Warn("reading passkey usage for the user list", "error", err)
		return nil
	}
	if usage == nil {
		usage = map[string]auth.PasskeyUsage{}
	}
	return usage
}

// passkeyHealthResponse is GET /users/passkey-health: what strands a
// passkey user under the current configuration (passkey plan R3), for the
// user list's banner.
type passkeyHealthResponse struct {
	OK                 bool     `json:"ok"`
	Warnings           []string `json:"warnings"`
	ForeignRPIDs       []string `json:"foreignRpIds"`
	ForeignCredentials int      `json:"foreignCredentials"`
	StrandedAccounts   int      `json:"strandedAccounts"`
}

// handlePasskeyHealth checks the stored passkeys against the passkey
// configuration, as startup does. Admin only; registered whether or not
// passkeys are available, since unavailability is what strands accounts.
func (s *Server) handlePasskeyHealth(w http.ResponseWriter, r *http.Request) {
	unavailable := func() {
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: 503, Message: "checking stored passkeys is unavailable"},
		})
	}
	if s.PasskeyAccounts == nil {
		unavailable()
		return
	}
	inv, err := s.PasskeyAccounts.PasskeyInventory(r.Context())
	if err != nil {
		s.Logger.Error("checking stored passkeys against the configuration", "error", err)
		unavailable()
		return
	}
	// Checked against the hostname in force, preset or saved: a passkey
	// bound to any other hostname cannot be used.
	rp, err := s.passkeyHostname(r.Context())
	if err != nil && !errors.Is(err, passkey.ErrNotConfigured) {
		s.Logger.Error("reading the passkey hostname", "error", err)
		unavailable()
		return
	}
	h := auth.CheckPasskeyHealth(inv, rp.RPID, err == nil)
	resp := passkeyHealthResponse{
		OK:                 h.OK(),
		Warnings:           h.Warnings(rp.RPID),
		ForeignRPIDs:       h.ForeignRPIDs,
		ForeignCredentials: h.ForeignCredentials,
		StrandedAccounts:   h.StrandedAccounts,
	}
	if resp.Warnings == nil {
		resp.Warnings = []string{}
	}
	if resp.ForeignRPIDs == nil {
		resp.ForeignRPIDs = []string{}
	}
	writeJSON(w, http.StatusOK, api.Response{Data: resp})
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

	// The store refuses deleting the last local admin, or the last one able
	// to sign in, under the lock passkey revocation takes (KTD17), so two
	// admins acting at once cannot each remove the other's way in.
	// The deleted account's tokens stop on its next request, not when its
	// cached session epoch runs out (passkey plan KTD6).
	defer s.TokenValidator.InvalidateEpoch(id)
	if err := s.LocalAuth.Store().DeleteLeavingAnAdmin(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, auth.ErrUserNotFound):
			writeJSON(w, http.StatusNotFound, api.Response{
				Error: &api.APIError{Code: 404, Message: "user not found"},
			})
		case errors.Is(err, auth.ErrLastAdmin):
			writeJSON(w, http.StatusConflict, api.Response{
				Error: &api.APIError{Code: 409, Message: auth.ErrLastAdmin.Error()},
			})
		default:
			s.Logger.Error("failed to delete user", "error", err)
			writeJSON(w, http.StatusInternalServerError, api.Response{
				Error: &api.APIError{Code: 500, Message: "failed to delete user"},
			})
		}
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
	// Which path runs decides whether the account's passkeys are removed, so
	// a hostname that cannot be read refuses the reset instead of guessing.
	passkeysOn, err := s.passkeysOn(r.Context())
	if err != nil {
		s.writePasskeysUnreadable(w, err)
		return
	}
	removedPasskeys := 0
	// Setting a password bumps the session epoch; drop the cached one so the
	// account's older sessions stop on their next request.
	defer s.TokenValidator.InvalidateEpoch(id)
	if passkeysOn {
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
