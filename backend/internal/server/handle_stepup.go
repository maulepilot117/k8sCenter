package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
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

// stepUpMethods returns the methods the user may re-verify with (KTD8): the
// account's strongest credential, chosen here and never by the client. OIDC
// users sign in at their IdP again; a local user with a passkey uses it and
// nothing weaker; other local users and LDAP users re-enter their password.
// Passkeys count only while a hostname is in force: without one (none
// saved, or the saved one is invalid) no passkey can verify. An error means
// the hostname or the account's passkeys could not be read.
func (s *Server) stepUpMethods(ctx context.Context, u *auth.User) ([]string, error) {
	switch {
	case u.Provider == "oidc":
		return []string{auth.StepUpMethodOIDC}, nil
	case u.Provider == "local" && s.Passkeys != nil:
		available, err := s.passkeysInForce(ctx)
		if err != nil {
			return nil, err
		}
		if !available {
			break
		}
		creds, err := s.Passkeys.Passkeys(ctx, u.ID)
		if err != nil {
			return nil, err
		}
		if len(creds) > 0 {
			return []string{auth.StepUpMethodPasskey}, nil
		}
	}
	return []string{auth.StepUpMethodPassword}, nil
}

// writeStepUpMethodsUnreadable answers 503 when the caller's step-up
// methods could not be read. Nothing is opened or refused on a guess.
func (s *Server) writeStepUpMethodsUnreadable(w http.ResponseWriter, err error) {
	s.Logger.Error("reading step-up methods", "error", err)
	writeJSON(w, http.StatusServiceUnavailable, api.Response{
		Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not check identity confirmation; try again"},
	})
}

// stepUpWindowSeconds is the window length the clients are told.
var stepUpWindowSeconds = int(auth.StepUpWindow.Seconds())

// stepUpCaller returns the signed-in caller, or writes 401 and reports false.
func stepUpCaller(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
	}
	return user, ok
}

// writeSignInAgain refuses a token without a session id. Such a token
// (minted before session ids existed) can never hold a window; signing in
// again issues one that can.
func writeSignInAgain(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, api.Response{
		Error: &api.APIError{Code: http.StatusUnauthorized, Message: "sign in again to continue"},
	})
}

// writeStepUpMethodUnavailable refuses a step-up method the caller's account
// cannot use, naming the methods it can.
func writeStepUpMethodUnavailable(w http.ResponseWriter, methods []string, message string) {
	writeJSON(w, http.StatusBadRequest, api.Response{
		Error: &api.APIError{
			Code:    http.StatusBadRequest,
			Message: message,
			Reason:  "step_up_method_unavailable",
			Extra:   map[string]any{"methods": methods},
		},
	})
}

// refuseStepUpMethod is writeStepUpMethodUnavailable for a caller whose
// methods are not read yet.
func (s *Server) refuseStepUpMethod(w http.ResponseWriter, r *http.Request, u *auth.User, message string) {
	methods, err := s.stepUpMethods(r.Context(), u)
	if err != nil {
		s.writeStepUpMethodsUnreadable(w, err)
		return
	}
	writeStepUpMethodUnavailable(w, methods, message)
}

// userIDProvider splits a user id of the form "<kind>:<providerID>:<rest>"
// (LDAP and OIDC ids), reporting false for another kind or an empty
// provider id.
func userIDProvider(u *auth.User, kind string) (providerID, rest string, ok bool) {
	parts := strings.SplitN(u.ID, ":", 3)
	if len(parts) != 3 || parts[0] != kind || parts[1] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// writeStepUpRequired writes the 428 refusal for a guarded action.
func writeStepUpRequired(w http.ResponseWriter, methods []string) {
	writeJSON(w, http.StatusPreconditionRequired, api.Response{
		Error: &api.APIError{
			Code:    http.StatusPreconditionRequired,
			Message: "confirm your identity to continue",
			Reason:  stepUpRequiredReason,
			Extra: map[string]any{
				"methods":       methods,
				"windowSeconds": stepUpWindowSeconds,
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
		user, ok := stepUpCaller(w, r)
		if !ok {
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
		methods, err := s.stepUpMethods(r.Context(), user)
		if err != nil {
			s.writeStepUpMethodsUnreadable(w, err)
			return
		}
		entry := s.newAuditEntry(r, user.Username, audit.ActionStepUp, audit.ResultDenied)
		entry.Detail = "step-up required: " + r.Method + " " + r.URL.Path
		s.AuditLogger.Log(r.Context(), entry)
		writeStepUpRequired(w, methods)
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
	user, ok := stepUpCaller(w, r)
	if !ok {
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
	methods, err := s.stepUpMethods(r.Context(), user)
	if err != nil {
		s.writeStepUpMethodsUnreadable(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: newStepUpStatus(methods, g, active)})
}

// newStepUpStatus describes the caller's window (g, when active) and the
// methods that open one.
func newStepUpStatus(methods []string, g auth.StepUpGrant, active bool) stepUpStatus {
	status := stepUpStatus{
		Active:        active,
		Methods:       methods,
		WindowSeconds: stepUpWindowSeconds,
	}
	if active {
		status.Method = g.Method
		status.ExpiresAt = &g.ExpiresAt
		if remaining := time.Until(g.ExpiresAt); remaining > 0 {
			status.RemainingSeconds = int(remaining.Round(time.Second).Seconds())
		}
	}
	return status
}

// dnPasswordVerifier re-checks a directory user's password by their DN
// (implemented by *auth.LDAPProvider).
type dnPasswordVerifier interface {
	VerifyPassword(ctx context.Context, userDN, password string) (*auth.User, error)
}

// verifyPasswordFunc checks the caller's password and returns the identity
// it belongs to.
type verifyPasswordFunc func(ctx context.Context, password string) (*auth.User, error)

// passwordStepUpVerifier returns how to verify the user's password: the
// local provider by username for local users, and for LDAP users the
// directory their id names ("ldap:<providerID>:<DN>"), by that DN. An LDAP
// user's Username is the entry's display name, which the directory's login
// search does not match, so it is never used to find them. ok is false for
// users who do not re-verify with a password (OIDC) or whose provider is no
// longer registered.
func (s *Server) passwordStepUpVerifier(u *auth.User) (verifyPasswordFunc, bool) {
	switch u.Provider {
	case "local":
		provider, ok := s.AuthRegistry.GetCredential("local")
		if !ok {
			return nil, false
		}
		return func(ctx context.Context, password string) (*auth.User, error) {
			return provider.Authenticate(ctx, auth.Credentials{Username: u.Username, Password: password})
		}, true
	case "ldap":
		providerID, dn, ok := userIDProvider(u, "ldap")
		if !ok || dn == "" {
			return nil, false
		}
		provider, ok := s.AuthRegistry.GetCredential(providerID)
		if !ok {
			return nil, false
		}
		directory, ok := provider.(dnPasswordVerifier)
		if !ok {
			return nil, false
		}
		return func(ctx context.Context, password string) (*auth.User, error) {
			return directory.VerifyPassword(ctx, dn, password)
		}, true
	}
	return nil, false
}

// handleStepUpPassword opens a step-up window for a local or LDAP user who
// re-enters their password (U3, KTD8, KTD10). Only the password is read
// from the body: the account is always the caller's own, so a body naming
// another user changes nothing. The verified identity must be the caller's
// (same user id), and attempts count against a per-user step-up allowance
// that is separate from sign-in, so exhausting it never blocks signing in.
// An account with a passkey is refused before its password is read: the
// password is weaker than its strongest method (KTD8).
func (s *Server) handleStepUpPassword(w http.ResponseWriter, r *http.Request) {
	user, ok := stepUpCaller(w, r)
	if !ok {
		return
	}
	methods, err := s.stepUpMethods(r.Context(), user)
	if err != nil {
		s.writeStepUpMethodsUnreadable(w, err)
		return
	}
	if slices.Contains(methods, auth.StepUpMethodPasskey) {
		writeStepUpMethodUnavailable(w, methods, "this account confirms its identity with a passkey, not a password")
		return
	}
	verify, ok := s.passwordStepUpVerifier(user)
	if !ok {
		writeStepUpMethodUnavailable(w, methods, "this account cannot confirm its identity with a password")
		return
	}
	if user.SessionID == "" {
		writeSignInAgain(w)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Password == "" || len(body.Password) > maxPasswordLen {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "password is required"},
		})
		return
	}

	if s.accountThrottle(w, r, "stepup", user.Provider+":"+user.ID, audit.ActionStepUp) {
		return
	}

	verified, err := verify(r.Context(), body.Password)
	if err == nil && verified.ID != user.ID {
		err = errors.New("verified identity is not the caller")
	}
	if err != nil {
		entry := s.newAuditEntry(r, user.Username, audit.ActionStepUp, audit.ResultFailure)
		entry.Detail = "password re-verification failed"
		s.AuditLogger.Log(r.Context(), entry)
		if errors.Is(err, auth.ErrLDAPTransient) {
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "the directory is unavailable; try again"},
			})
			return
		}
		// 403, not 401: the caller is signed in, and both clients read 401
		// as "the session expired" (refresh, then sign-in), which a mistyped
		// password must not trigger. api.ts never treats a 403 under
		// /v1/auth/ as a permission change.
		writeJSON(w, http.StatusForbidden, api.Response{
			Error: &api.APIError{Code: http.StatusForbidden, Message: "incorrect password", Reason: "step_up_failed"},
		})
		return
	}

	g, err := s.StepUpGrants.Grant(r.Context(), user.SessionID, user.ID, auth.StepUpMethodPassword, auth.StepUpWindow)
	if err != nil {
		s.Logger.Error("opening step-up window", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not confirm your identity; try again"},
		})
		return
	}
	entry := s.newAuditEntry(r, user.Username, audit.ActionStepUp, audit.ResultSuccess)
	entry.Detail = "method: " + auth.StepUpMethodPassword
	s.AuditLogger.Log(r.Context(), entry)
	writeJSON(w, http.StatusOK, api.Response{Data: newStepUpStatus(methods, g, true)})
}

// handleStepUpEnd closes the caller's step-up window early ("end
// elevation"). Ending a window that is not open is not an error.
func (s *Server) handleStepUpEnd(w http.ResponseWriter, r *http.Request) {
	user, ok := stepUpCaller(w, r)
	if !ok {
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
