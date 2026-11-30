package server

import (
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// Step-up re-verification (passkey plan KTD5, KTD7, KTD8). A guarded action
// runs only while the caller's sign-in session holds an unexpired grant in
// s.StepUpGrants; otherwise it is refused with 428 and the methods the user
// can re-verify with. 428 is used because both clients treat 401 as "sign in
// again" and 403 as "refetch permissions".

// stepUpRequiredReason is the APIError.Reason (and the exec error frame
// reason) for a refused guarded action.
const stepUpRequiredReason = "step_up_required"

// stepUpMethods returns the methods the user may re-verify with, strongest
// first (KTD8): OIDC users sign in at their IdP again; local and LDAP users
// re-enter their password. PR2 puts passkey first for local users with one.
func stepUpMethods(u *auth.User) []string {
	if u.Provider == "oidc" {
		return []string{auth.StepUpMethodOIDC}
	}
	return []string{auth.StepUpMethodPassword}
}

// writeStepUpRequired writes the 428 refusal for a guarded action.
func writeStepUpRequired(w http.ResponseWriter, u *auth.User) {
	writeJSON(w, http.StatusPreconditionRequired, api.Response{
		Error: &api.APIError{
			Code:    http.StatusPreconditionRequired,
			Message: "confirm your identity to continue",
			Reason:  stepUpRequiredReason,
			Extra: map[string]any{
				"methods":       stepUpMethods(u),
				"windowSeconds": int(auth.StepUpWindow.Seconds()),
			},
		},
	})
}

// requireStepUp lets a request through only while the caller's session
// holds an active step-up grant. A refusal is audited as denied. A token
// without a session id (minted before the "sid" claim) never matches a
// grant. If the grant store cannot be read the request is refused (fail
// closed), not let through.
func (s *Server) requireStepUp(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := auth.UserFromContext(r.Context())
		if !ok {
			writeJSON(w, http.StatusUnauthorized, api.Response{
				Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
			})
			return
		}
		_, active, err := s.StepUpGrants.Active(r.Context(), user.SessionID, user.ID)
		if err != nil {
			s.Logger.Error("reading step-up grant", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not check identity confirmation; try again"},
			})
			return
		}
		if active {
			next.ServeHTTP(w, r)
			return
		}
		entry := s.newAuditEntry(r, user.Username, audit.ActionStepUp, audit.ResultDenied)
		entry.Detail = "step-up required: " + r.Method + " " + r.URL.Path
		s.AuditLogger.Log(r.Context(), entry)
		writeStepUpRequired(w, user)
	})
}

// stepUpStatus is the GET /auth/stepup response.
type stepUpStatus struct {
	Active bool `json:"active"`
	// Method and ExpiresAt describe the open window; omitted when inactive.
	Method           string     `json:"method,omitempty"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	RemainingSeconds int        `json:"remainingSeconds"`
	// Methods are what the caller can re-verify with, strongest first.
	Methods       []string `json:"methods"`
	WindowSeconds int      `json:"windowSeconds"`
}

// handleStepUpStatus reports whether the caller's session holds an open
// step-up window, and how the caller can open one.
func (s *Server) handleStepUpStatus(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
		return
	}
	g, active, err := s.StepUpGrants.Active(r.Context(), user.SessionID, user.ID)
	if err != nil {
		s.Logger.Error("reading step-up grant", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read identity confirmation"},
		})
		return
	}
	status := stepUpStatus{
		Active:        active,
		Methods:       stepUpMethods(user),
		WindowSeconds: int(auth.StepUpWindow.Seconds()),
	}
	if active {
		status.Method = g.Method
		status.ExpiresAt = &g.ExpiresAt
		if remaining := time.Until(g.ExpiresAt); remaining > 0 {
			status.RemainingSeconds = int(remaining.Round(time.Second).Seconds())
		}
	}
	writeJSON(w, http.StatusOK, api.Response{Data: status})
}

// handleStepUpEnd closes the caller's step-up window early ("end
// elevation"). Ending a window that is not open is not an error.
func (s *Server) handleStepUpEnd(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
		return
	}
	if user.SessionID != "" {
		if err := s.StepUpGrants.Revoke(r.Context(), user.SessionID); err != nil {
			s.Logger.Error("ending step-up window", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not end identity confirmation; try again"},
			})
			return
		}
	}
	s.AuditLogger.Log(r.Context(), s.newAuditEntry(r, user.Username, audit.ActionStepUpEnd, audit.ResultSuccess))
	writeJSON(w, http.StatusOK, api.Response{Data: map[string]bool{"active": false}})
}
