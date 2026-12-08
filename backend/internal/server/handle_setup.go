package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/pkg/api"
)

const (
	maxAuthBodySize = 1 << 16 // 64 KB — more than enough for auth payloads
	maxPasswordLen  = 128
	maxUsernameLen  = 253 // k8s username limit
)

var validUsername = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]*$`)

// handleSetupStatus returns whether the instance needs initial setup.
// Public endpoint — only returns a boolean, never leaks user count or settings state.
func (s *Server) handleSetupStatus(w http.ResponseWriter, r *http.Request) {
	count, err := s.LocalAuth.Store().Count(r.Context())
	if err != nil {
		s.Logger.Error("failed to count users for setup status", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "internal error"},
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{
		Data: map[string]any{
			"needsSetup": count == 0,
		},
	})
}

// handleSetupInit creates the first admin user. Returns 410 Gone if any user exists.
func (s *Server) handleSetupInit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)

	var req struct {
		Username   string `json:"username"`
		Password   string `json:"password"`
		SetupToken string `json:"setupToken,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid request body"},
		})
		return
	}

	if req.Username == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "username and password are required"},
		})
		return
	}

	if len(req.Username) > maxUsernameLen || !validUsername.MatchString(req.Username) {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid username format"},
		})
		return
	}

	if len(req.Password) < 8 || len(req.Password) > maxPasswordLen {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "password must be 8-128 characters"},
		})
		return
	}

	// Per-account throttle (P2-1 part 2). Setup is one-shot — only the
	// first call succeeds, every subsequent call returns 410 — but
	// audit-listed setup-probing benefits from a per-username bucket
	// so an attacker iterating likely admin names ("admin", "root",
	// "administrator") is throttled independently of the global IP
	// bucket.
	if s.accountThrottle(w, r, "setup", req.Username, audit.ActionSetup) {
		return
	}

	if s.setupGateRefused(w, r, req.Username, req.SetupToken) {
		return
	}

	// Atomic: checks no users exist AND creates under the same lock.
	user, err := s.LocalAuth.CreateFirstUser(r.Context(), req.Username, req.Password, []string{"admin"})
	if err != nil {
		if errors.Is(err, auth.ErrSetupCompleted) {
			writeJSON(w, http.StatusGone, setupCompleted)
			return
		}
		s.Logger.Error("failed to create admin user", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to create admin user"},
		})
		return
	}

	entry := s.newAuditEntry(r, user.Username, audit.ActionSetup, audit.ResultSuccess)
	entry.Detail = "initial admin account created"
	s.AuditLogger.Log(r.Context(), entry)

	writeJSON(w, http.StatusCreated, api.Response{
		Data: map[string]any{
			"username": user.Username,
			"created":  true,
		},
	})
}

// setupGateRefused applies the setup gate (finding P1-1) to a setup request
// for username carrying setupToken. It answers 403 and returns true when the
// request may not run setup.
func (s *Server) setupGateRefused(w http.ResponseWriter, r *http.Request, username, setupToken string) bool {
	// P1-1: Setup token gate.
	//
	// If SetupToken is configured, a constant-time comparison is required
	// (existing behaviour, unchanged).
	//
	// If SetupToken is NOT configured, the request is only allowed when
	// BOTH of the following are true:
	//   1. The request originates from a loopback address (127.x.x.x or ::1).
	//   2. Config.Dev is true.
	//
	// All other cases — including non-loopback peers in dev mode, or loopback
	// peers in production — are rejected with 403 so that a freshly deployed
	// instance without a setup token cannot be taken over from the network.
	if s.Config.Auth.SetupToken == "" {
		// P1-1: loopback + dev gate.
		//
		// Use the socket-level peer address captured by CaptureSocketPeer
		// BEFORE chi's RealIP overwrote r.RemoteAddr. This prevents an
		// attacker from spoofing loopback via "X-Forwarded-For: 127.0.0.1"
		// from a non-loopback connection (Finding #1+#8, ce-code-review
		// 2026-05-22).
		//
		// Fall back to r.RemoteAddr when the middleware was not in the
		// chain (e.g., in tests that construct bare requests without routing
		// through the full stack), but log a warning so misconfigured order
		// is visible in production logs.
		rawPeer := middleware.SocketPeerFromContext(r.Context())
		if rawPeer == "" {
			s.Logger.Warn("SocketPeerFromContext returned empty — CaptureSocketPeer may be missing from the middleware chain; falling back to r.RemoteAddr (finding P1-1 defense degraded)",
				slog.String("remoteAddr", r.RemoteAddr),
			)
			rawPeer = r.RemoteAddr
		}

		host, _, err := net.SplitHostPort(rawPeer)
		if err != nil {
			// Fallback: treat the raw string as the IP (covers unit-test
			// scenarios where RemoteAddr may not include a port).
			host = rawPeer
		}
		peerIP := net.ParseIP(host)
		isLoopback := peerIP != nil && peerIP.IsLoopback()

		if !isLoopback || !s.Config.Dev {
			s.Logger.Warn("setup init rejected: setup token required for non-loopback setup (finding P1-1)",
				"socketPeer", rawPeer,
				"dev", s.Config.Dev,
				"isLoopback", isLoopback,
			)
			s.AuditLogger.Log(r.Context(), s.newAuditEntry(r, "", audit.ActionSetup, audit.ResultFailure))
			writeJSON(w, http.StatusForbidden, api.Response{
				Error: &api.APIError{
					Code:    403,
					Message: "setup token required; configure KUBECENTER_AUTH_SETUPTOKEN before remote setup",
				},
			})
			return true
		}
	} else {
		// Verify setup token if configured — constant-time comparison.
		if subtle.ConstantTimeCompare([]byte(setupToken), []byte(s.Config.Auth.SetupToken)) != 1 {
			s.Logger.Warn("setup init rejected: invalid setup token", "remoteAddr", r.RemoteAddr)
			// Audit the rejected setup attempt: an attacker probing the
			// setup-token endpoint otherwise leaves no trace until the
			// IP rate-limit middleware kicks in. The sibling no-token
			// branch already audits — keeping parity here closes the
			// gap (Phase 3 review, audit P2-1 cluster).
			entry := s.newAuditEntry(r, username, audit.ActionSetup, audit.ResultFailure)
			entry.Detail = "invalid setup token"
			s.AuditLogger.Log(r.Context(), entry)
			writeJSON(w, http.StatusForbidden, api.Response{
				Error: &api.APIError{Code: 403, Message: "invalid setup token"},
			})
			return true
		}
	}
	return false
}

// setupPasskeyRequest is a request to begin or finish registering the first
// admin's passkey (passkey plan R13, KTD19). Finish also carries the
// ceremony id, the browser's credential and the passkey's name.
type setupPasskeyRequest struct {
	Username   string `json:"username"`
	SetupToken string `json:"setupToken,omitempty"`
	passkeyFinish
	Name string `json:"name,omitempty"`
}

// decodeSetupPasskey reads a setup passkey request, checks its username,
// and applies the per-account throttle and the setup gate. It answers and
// returns false when the request may go no further.
func (s *Server) decodeSetupPasskey(w http.ResponseWriter, r *http.Request) (setupPasskeyRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var req setupPasskeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid request body"},
		})
		return req, false
	}
	if req.Username == "" || len(req.Username) > maxUsernameLen || !validUsername.MatchString(req.Username) {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid username format"},
		})
		return req, false
	}
	if s.accountThrottle(w, r, "setup", req.Username, audit.ActionSetup) {
		return req, false
	}
	if s.setupGateRefused(w, r, req.Username, req.SetupToken) {
		return req, false
	}
	return req, true
}

// setupCompleted is the answer once any account exists.
var setupCompleted = api.Response{Error: &api.APIError{Code: http.StatusGone, Message: "setup already completed"}}

// handleSetupPasskeyBegin starts registering the first admin's passkey. It
// creates no account; finish does, once the passkey verifies.
func (s *Server) handleSetupPasskeyBegin(w http.ResponseWriter, r *http.Request) {
	req, ok := s.decodeSetupPasskey(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	count, err := s.LocalAuth.Store().Count(ctx)
	if err != nil {
		s.Logger.Error("counting users before setup", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "internal error"},
		})
		return
	}
	if count != 0 {
		writeJSON(w, http.StatusGone, setupCompleted)
		return
	}
	creation, id, err := s.Passkeys.BeginSetupRegistration(ctx, req.Username)
	if err != nil {
		s.Logger.Error("beginning setup registration", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to begin passkey registration"},
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: passkeyCeremony{CeremonyID: id, Options: creation}})
}

// handleSetupPasskeyFinish verifies the first admin's passkey, creates the
// admin without a password, and signs them in.
func (s *Server) handleSetupPasskeyFinish(w http.ResponseWriter, r *http.Request) {
	req, ok := s.decodeSetupPasskey(w, r)
	if !ok {
		return
	}
	if !validCeremonyID(req.CeremonyID) || len(req.Credential) == 0 {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid request body"},
		})
		return
	}
	ctx := r.Context()
	createAdmin := func(ctx context.Context, username string) (string, error) {
		// The gate and throttle ran for the username in this request; the
		// ceremony must have begun for the same one.
		if username != req.Username {
			return "", passkey.ErrVerification
		}
		// Atomic: checks no users exist AND creates under the same lock.
		user, err := s.LocalAuth.CreateFirstUserWithoutPassword(ctx, username, []string{"admin"})
		if err != nil {
			return "", err
		}
		return user.ID, nil
	}
	cred, err := s.Passkeys.FinishSetupRegistration(ctx, req.CeremonyID, req.Credential, req.Name, createAdmin)
	if err != nil {
		s.refuseSetupPasskey(w, r, req.Username, err)
		return
	}

	entry := s.newAuditEntry(r, req.Username, audit.ActionSetup, audit.ResultSuccess)
	entry.Detail = "initial admin account created with passkey " + cred.Name + "; no password"
	s.AuditLogger.Log(ctx, entry)

	user, err := s.AuthRegistry.GetUserByID("local", cred.UserID)
	var token string
	if err == nil {
		token, _, err = s.issueTokenPair(w, user, true /* cookieMode */)
	}
	if err != nil {
		// The admin and their passkey exist; they sign in with it.
		s.Logger.Error("signing in after setup", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "the admin account was created, but signing you in failed; sign in with your passkey"},
		})
		return
	}
	writeJSON(w, http.StatusCreated, api.Response{Data: sessionTokens{
		AccessToken: token, ExpiresIn: int(auth.AccessTokenLifetime.Seconds()),
	}})
}

// refuseSetupPasskey answers a setup registration that did not complete.
func (s *Server) refuseSetupPasskey(w http.ResponseWriter, r *http.Request, username string, err error) {
	if errors.Is(err, auth.ErrSetupCompleted) {
		writeJSON(w, http.StatusGone, setupCompleted)
		return
	}
	status, message := http.StatusInternalServerError, "failed to create admin user"
	switch {
	case errors.Is(err, auth.ErrPasskeyNameInvalid):
		status, message = http.StatusBadRequest, auth.ErrPasskeyNameInvalid.Error()
	case errors.Is(err, passkey.ErrVerification):
		status, message = http.StatusBadRequest, "the passkey could not be verified"
		s.logPasskeyRefusal(r, "setup", username, err)
		entry := s.newAuditEntry(r, username, audit.ActionSetup, audit.ResultFailure)
		entry.Detail = "passkey registration failed"
		s.AuditLogger.Log(r.Context(), entry)
	default:
		s.Logger.Error("finishing setup registration", "error", err)
	}
	writeJSON(w, status, api.Response{Error: &api.APIError{Code: status, Message: message}})
}
