package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/pkg/api"
	"k8s.io/apimachinery/pkg/labels"
)

// accountThrottle applies a per-username rate-limit bucket on the
// supplied RateLimiter against the namespaced key "<purpose>:<user>".
// Username is case-folded so "Admin" / "admin" / "ADMIN" share one
// bucket — without this an attacker could rotate case to multiply the
// per-account budget. On rate-limit hit emits an [audit.ActionRateLimited]
// entry and writes a 429 with Retry-After; returns true so the caller
// can early-return. Successful login does NOT reset the bucket, so an
// attacker can't mix valid creds with brute-force attempts to extend
// the budget. Audit finding P2-1 part 2 (2026-05-22).
func (s *Server) accountThrottle(w http.ResponseWriter, r *http.Request, purpose, username string, action audit.Action) bool {
	if username == "" {
		return false
	}
	key := purpose + ":" + strings.ToLower(username)
	allowed, retry, err := s.RateLimiter.CheckKeyContext(r.Context(), key)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		clusterRequestError(w, http.StatusServiceUnavailable, "rate check unavailable, retry later")
		return true
	}
	if allowed {
		return false
	}
	entry := s.newAuditEntry(r, username, audit.ActionRateLimited, audit.ResultDenied)
	entry.Detail = fmt.Sprintf("%s account throttle: %s (retry %ds)", purpose, action, retry)
	s.AuditLogger.Log(r.Context(), entry)
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	writeJSON(w, http.StatusTooManyRequests, api.Response{
		Error: &api.APIError{
			Code:    429,
			Message: "too many attempts",
			Detail:  fmt.Sprintf("try again in %d seconds", retry),
		},
	})
	return true
}

// ldapGracePeriod bounds how long after the last successful LDAP
// revalidation the refresh handler will fall back to cached identity
// during a transient LDAP outage. A 5-minute window is short enough
// that a sustained outage cannot indefinitely extend access for a
// user whose identity was revoked in the directory, but long enough
// that brief LDAP server flips don't evict every active session at
// once. Audit finding P2-3 (2026-05-22).
const ldapGracePeriod = 5 * time.Minute

// RefreshTokenRate is how many POST /auth/refresh requests one IP may make a
// minute. Refresh has its own bucket because it is not a guessing target: it
// succeeds only with a valid, server-stored refresh token that rotates on use.
// It still needs a generous ceiling because the web client keeps its access
// token in memory and refreshes on every full page load. On the 5-a-minute
// sign-in bucket, the sixth page in a minute signed the user out, and every
// browser behind the frontend proxy shares one IP.
const RefreshTokenRate = 120

// handleLogin authenticates a user via credential-based providers (local, LDAP).
// The optional "provider" field in the request body selects which provider to use (default: "local").
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)

	var creds auth.Credentials
	if err := json.NewDecoder(r.Body).Decode(&creds); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid request body"},
		})
		return
	}

	if creds.Username == "" || creds.Password == "" {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "username and password are required"},
		})
		return
	}

	if len(creds.Username) > maxUsernameLen || len(creds.Password) > maxPasswordLen {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid credentials"},
		})
		return
	}

	// Per-account throttle BEFORE provider lookup so an attacker who
	// already knows the rate-limit budget can't multiply it by varying
	// the provider field. Audit finding P2-1 part 2 (2026-05-22).
	if s.accountThrottle(w, r, "login", creds.Username, audit.ActionLogin) {
		return
	}

	// Select provider (default: "local")
	providerID := creds.Provider
	if providerID == "" {
		providerID = "local"
	}

	provider, ok := s.AuthRegistry.GetCredential(providerID)
	if !ok {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "unknown auth provider"},
		})
		return
	}

	user, err := provider.Authenticate(r.Context(), creds)
	if err != nil {
		entry := s.newAuditEntry(r, creds.Username, audit.ActionLogin, audit.ResultFailure)
		entry.Detail = "invalid credentials (provider: " + providerID + ")"
		s.AuditLogger.Log(r.Context(), entry)
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: 401, Message: "invalid credentials"},
		})
		return
	}

	// A local sign-in starts at the session epoch read with the password
	// hash, so a sign-in-method change that commits after that read ends
	// this session too (KTD6). LDAP has no epoch.
	// The native client uses the existing body-mode refresh protocol.
	// Ordinary browser sessions retain HttpOnly cookie delivery.
	bodyMode := r.Header.Get("X-K8sCenter-Client") == "mobile" && r.Header.Get("Cookie") == "" && r.Header.Get("Origin") == ""
	if bodyMode {
		scope, e := s.sessionScope(r.Context(), user)
		if e != nil {
			clusterRequestError(w, 503, "session check unavailable")
			return
		}
		if scope == auth.ScopeEnroll {
			writeJSON(w, 403, api.Response{Error: &api.APIError{Code: 403, Reason: middleware.ReasonPasskeyEnrollmentRequired, Message: "register a passkey on the web to continue"}})
			return
		}
	}
	var accessToken, refreshToken string
	if user.Provider == "local" {
		accessToken, refreshToken, err = s.issueSignInTokens(w, user, !bodyMode, user.SessionEpoch)
	} else {
		accessToken, refreshToken, err = s.issueTokenPair(w, user, !bodyMode)
	}
	if err != nil {
		s.Logger.Error("failed to issue tokens", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to issue token"},
		})
		return
	}

	s.AuditLogger.Log(r.Context(), s.newAuditEntry(r, user.Username, audit.ActionLogin, audit.ResultSuccess))

	data := map[string]any{"accessToken": accessToken, "expiresIn": int(auth.AccessTokenLifetime.Seconds())}
	if bodyMode {
		data["refreshToken"] = refreshToken
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, api.Response{Data: data})
}

// handleRefresh exchanges a valid refresh token for a new access token.
// Implements refresh token rotation — the old token is invalidated.
// Works across all provider types (local, OIDC, LDAP).
//
// The token is read from the refresh_token httpOnly cookie when present
// (web flow). When the cookie is absent, the body is decoded as JSON and
// the "refreshToken" field is used (mobile flow). Body-mode responses
// include the new refresh token in JSON; cookie-mode responses do not.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	var refreshTokenIn string
	bodyMode := false

	if cookie, cerr := r.Cookie("refresh_token"); cerr == nil {
		refreshTokenIn = cookie.Value
	} else {
		var body struct {
			RefreshToken string `json:"refreshToken"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
		if jerr := json.NewDecoder(r.Body).Decode(&body); jerr != nil || body.RefreshToken == "" {
			entry := s.newAuditEntry(r, "", audit.ActionRefresh, audit.ResultFailure)
			entry.Detail = "missing or malformed refresh token (body mode)"
			s.AuditLogger.Log(r.Context(), entry)
			writeJSON(w, http.StatusUnauthorized, api.Response{
				Error: &api.APIError{Code: 401, Message: "missing refresh token"},
			})
			return
		}
		refreshTokenIn = body.RefreshToken
		bodyMode = true
	}

	// Audit finding P2-2 (2026-05-22) — Rotate atomically removes the
	// session in a single sync.Map.LoadAndDelete. Two concurrent
	// refreshers can therefore never both mint a successor pair; the
	// loser observes ErrSessionNotFound and is rejected. If post-rotate
	// work (issueTokenPair, user lookup) fails for the winner, we
	// Restore the session so the client can retry with the same refresh
	// token rather than being silently logged out by a transient
	// failure (issue #274's original intent, now race-free).
	session, err := s.readRefresh(r, refreshTokenIn, false)
	if err != nil {
		if s.Pilot != nil && !errors.Is(err, auth.ErrSessionNotFound) {
			clusterRequestError(w, 503, "session store unavailable, retry refresh")
			return
		}
		entry := s.newAuditEntry(r, "", audit.ActionRefresh, audit.ResultFailure)
		entry.Detail = "invalid or expired refresh token"
		s.AuditLogger.Log(r.Context(), entry)
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: 401, Message: "invalid or expired refresh token"},
		})
		return
	}

	// Resolve the User. LDAP sessions revalidate against the directory
	// on every refresh (audit P2-3); OIDC sessions reuse the cached user
	// (their 1h cap propagates IdP revocation); local sessions look up
	// the live row from the in-memory store.
	var (
		user            *auth.User
		lastRevalidated = time.Now() // refreshed identity → new high-water mark
		auditDetail     string       // non-empty signals a non-standard success (e.g. LDAP grace fallback) to the final audit emit
	)
	switch session.Provider {
	case "ldap":
		var rerr error
		user, lastRevalidated, auditDetail, rerr = s.revalidateLDAPSession(w, r, session)
		if rerr != nil {
			// The LDAP helper wrote the failure response. Managed sessions
			// remain unspent on temporary directory failures.
			return
		}
	default:
		managedLocal := s.Pilot != nil && session.Provider == "local"
		if session.CachedUser != nil && !managedLocal {
			user = session.CachedUser
			// Rotating cached OIDC claims does not refresh membership.
			// Investigations bound its age from the original sign-in.
			if session.Provider == "oidc" {
				lastRevalidated = session.LastRevalidated
			}
		} else {
			if managedLocal {
				user, err = s.LocalAuth.GetUserByIDContext(r.Context(), session.UserID)
				if err != nil && !errors.Is(err, auth.ErrUserNotFound) {
					clusterRequestError(w, http.StatusServiceUnavailable, "account lookup unavailable, retry refresh")
					return
				}
			} else {
				user, err = s.AuthRegistry.GetUserByID(session.Provider, session.UserID)
			}
			if err != nil {
				// User no longer exists — the session is genuinely stale.
				// Rotate already removed the row, so subsequent refreshes
				// with the same token will return 401 (not-found) without
				// re-running this dead lookup. No Restore.
				entry := s.newAuditEntry(r, "", audit.ActionRefresh, audit.ResultFailure)
				entry.Detail = "user no longer present for provider " + session.Provider
				s.AuditLogger.Log(r.Context(), entry)
				writeJSON(w, http.StatusUnauthorized, api.Response{
					Error: &api.APIError{Code: 401, Message: "user not found"},
				})
				return
			}
		}
	}

	// A local session signed in before the account's session epoch moved
	// (passkey enrolled or removed, enrollment link redeemed, recovery) is
	// over (passkey plan KTD6, AE10). Rotate already removed it, so it is
	// not restored. When the epoch cannot be read the session is restored
	// and the client told to retry, so a database blip signs nobody out.
	if session.Provider == "local" {
		switch err := s.TokenValidator.CheckEpoch(r.Context(), session.Provider, session.UserID, session.SessionEpoch); {
		case errors.Is(err, auth.ErrSessionRevoked):
			entry := s.newAuditEntry(r, user.Username, audit.ActionRefresh, audit.ResultFailure)
			entry.Detail = "session signed out: the account's sign-in methods changed"
			s.AuditLogger.Log(r.Context(), entry)
			writeJSON(w, http.StatusUnauthorized, api.Response{
				Error: &api.APIError{Code: 401, Message: "session has been signed out"},
			})
			return
		case err != nil:
			if s.Pilot == nil {
				s.Sessions.Restore(session)
			}
			s.Logger.Error("checking session epoch on refresh", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: 503, Message: "session check unavailable, try again"},
			})
			return
		}
		// Mint at the session's epoch, never a newer one: a bump that races
		// this refresh must still end the tokens it issues.
		refreshed := *user
		refreshed.SessionEpoch = session.SessionEpoch
		user = &refreshed
	}

	// The mobile app cannot register a passkey, so under the
	// require-passkeys policy its password session ends here with a reason
	// it shows as "enroll on the web" (passkey plan KTD14). The web gets an
	// enroll-only session instead (issueTokenPairAt).
	if bodyMode {
		switch scope, err := s.sessionScope(r.Context(), user); {
		case err != nil:
			if s.Pilot == nil {
				s.Sessions.Restore(session)
			}
			s.Logger.Error("checking the require-passkeys policy on refresh", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: 503, Message: "session check unavailable, try again"},
			})
			return
		case scope == auth.ScopeEnroll:
			entry := s.newAuditEntry(r, user.Username, audit.ActionRefresh, audit.ResultFailure)
			entry.Detail = "mobile session ended: the account must register a passkey on the web"
			s.AuditLogger.Log(r.Context(), entry)
			writeJSON(w, http.StatusForbidden, api.Response{
				Error: &api.APIError{Code: 403, Message: "register a passkey on the web to continue",
					Reason: middleware.ReasonPasskeyEnrollmentRequired},
			})
			return
		}
	}

	// In body-mode (mobile) we skip setting the cookie — the new refresh
	// token is echoed in the JSON response. In cookie-mode (web) we keep
	// the existing httpOnly cookie behaviour. The LDAP grace fallback
	// path preserves the original LastRevalidated timestamp so a
	// sustained outage cannot extend revoked-user access beyond the
	// 5-minute grace window.
	// Passing the rotated session's id keeps the sign-in session (and any
	// step-up grant keyed to it) alive across rotation.
	accessToken, newRefreshToken, err := s.publishSession(w, user, !bodyMode, lastRevalidated, session.SessionID, session)
	if err != nil {
		// Token mint failed — Restore the original session so the
		// client can retry. The new sentinel uses the original
		// ExpiresAt, so retry windows shrink correctly over time.
		if s.Pilot == nil {
			s.Sessions.Restore(session)
		}
		if errors.Is(err, auth.ErrSessionNotFound) {
			clusterRequestError(w, http.StatusUnauthorized, "session ended")
			return
		}
		s.Logger.Error("failed to issue tokens", "error", err)
		failEntry := s.newAuditEntry(r, user.Username, audit.ActionRefresh, audit.ResultFailure)
		failEntry.Detail = "issueTokenPair failed; session restored for client retry"
		s.AuditLogger.Log(r.Context(), failEntry)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to issue token"},
		})
		return
	}
	// An OIDC refresh never asks the IdP, so the 1h cap must count from
	// sign-in, not from this refresh: the successor inherits the rotated
	// session's expiry. LDAP revalidates on every refresh and may slide.
	if s.Pilot == nil && session.Provider == "oidc" {
		s.Sessions.CapExpiry(newRefreshToken, session.ExpiresAt)
	}

	// A routine refresh is not audited: the client refreshes on every page
	// load and every 15 minutes, which buried the audit log in "refresh"
	// rows. Failed refreshes, and a success that is not routine (an LDAP
	// session allowed through on its grace window), are still recorded.
	if auditDetail != "" {
		successEntry := s.newAuditEntry(r, user.Username, audit.ActionRefresh, audit.ResultSuccess)
		successEntry.Detail = auditDetail
		s.AuditLogger.Log(r.Context(), successEntry)
	}

	respData := map[string]any{
		"accessToken": accessToken,
		"expiresIn":   int(auth.AccessTokenLifetime.Seconds()),
	}
	if bodyMode {
		respData["refreshToken"] = newRefreshToken
		// Mirror the mobile-exchange response shape so mobile clients can
		// schedule their next refresh without re-deriving the TTL. Cookie-
		// mode callers learn the lifetime from the Set-Cookie Max-Age and
		// shouldn't need to read it from the JSON body, so we keep the web
		// shape unchanged.
		respData["refreshExpiresIn"] = int(auth.RefreshLifetimeFor(user.Provider).Seconds())
	}
	writeJSON(w, http.StatusOK, api.Response{Data: respData})
}

// revalidateLDAPSession re-authorises an LDAP user against the directory
// during a token refresh. On success returns the freshly mapped user, a
// fresh LastRevalidated timestamp, and an optional audit detail string
// (non-empty only on grace-window fallback). On failure writes the 401
// response, emits the audit entry, and returns a non-nil error so the
// caller can abort without retrying.
//
// Failure modes and Restore behaviour:
//   - Malformed UserID, unknown provider ID, type mismatch: definitive
//     401, NO Restore (session metadata is broken; re-login is the only
//     path forward).
//   - Definitive Revalidate rejection (user gone, ambiguous, malformed
//     DN): definitive 401, NO Restore (user is genuinely gone from the
//     directory).
//   - Transient Revalidate error WITHIN grace window AND with prior
//     CachedUser: fall back to last-known identity, audit-flag the
//     grace event via the auditDetail return so the caller's single
//     final audit emit carries the grace context. Preserves the
//     original LastRevalidated on the successor session so subsequent
//     refreshes during a sustained outage observe an ever-shrinking
//     grace window rather than restarting it on every refresh.
//   - Transient Revalidate error OUTSIDE the grace window: 401 + Restore.
//     The outage is transient by classification; the client should be
//     able to retry once LDAP recovers rather than being forced to
//     re-authenticate. The restored session's LastRevalidated stays
//     stale, so retries during continued outage keep hitting this
//     branch (correct behaviour).
//
// Audit finding P2-3 (2026-05-22). Returned auditDetail also closes
// the double-emit bug surfaced by the Phase 3 review: previously this
// helper emitted a Success+grace audit entry inline AND the caller's
// final success emit ALSO fired, producing two rows per refresh.
func (s *Server) revalidateLDAPSession(w http.ResponseWriter, r *http.Request, session *auth.RefreshSession) (*auth.User, time.Time, string, error) {
	// UserID format from ldap.go mapToUser: "ldap:<providerID>:<DN>".
	// DN may contain colons in attribute values, so split into exactly 3.
	parts := strings.SplitN(session.UserID, ":", 3)
	if len(parts) != 3 || parts[0] != "ldap" || parts[1] == "" || parts[2] == "" {
		s.Logger.Error("malformed LDAP session userID", "userID", session.UserID)
		s.writeLDAPRefreshFailure(w, r, "", "", "malformed session", "session invalid")
		return nil, time.Time{}, "", errors.New("malformed LDAP session userID")
	}
	providerID, userDN := parts[1], parts[2]

	// Username for audit attribution — pulled from CachedUser when
	// available so failure rows in the audit table link to the actual
	// account rather than the empty string. Earlier code passed "" on
	// every LDAP refresh-failure branch, breaking "who got kicked out
	// when LDAP came back" queries.
	username := ""
	if session.CachedUser != nil {
		username = session.CachedUser.Username
	}

	provider, ok := s.AuthRegistry.GetCredential(providerID)
	if !ok {
		s.Logger.Error("LDAP provider not found for refresh", "providerID", providerID)
		s.writeLDAPRefreshFailure(w, r, username, providerID, "provider not registered", "auth provider unavailable")
		return nil, time.Time{}, "", errors.New("LDAP provider not registered")
	}
	ldapProvider, ok := provider.(*auth.LDAPProvider)
	if !ok {
		s.Logger.Error("registered provider is not LDAP", "providerID", providerID, "type", provider.Type())
		s.writeLDAPRefreshFailure(w, r, username, providerID, "provider type mismatch", "session invalid")
		return nil, time.Time{}, "", errors.New("provider type mismatch")
	}

	user, err := ldapProvider.Revalidate(r.Context(), userDN)
	return s.finishLDAPRefresh(w, r, session, username, providerID, user, err)
}

func (s *Server) finishLDAPRefresh(w http.ResponseWriter, r *http.Request, session *auth.RefreshSession, username, providerID string, user *auth.User, err error) (*auth.User, time.Time, string, error) {
	if s.Pilot != nil && err == nil {
		observed, clockErr := s.Pilot.Policy.DirectoryTime(r.Context(), time.Now())
		if clockErr != nil {
			clusterRequestError(w, 503, "could not verify directory identity")
			return nil, time.Time{}, "", clockErr
		}
		identity, ok := user.ShadowIdentity(observed)
		switch {
		case user != nil && user.ID != session.UserID:
			err = auth.ErrInvalidCredentials
		case !ok:
			// A failed group search leaves no verified evidence. Do not
			// authorize from the cache or revoke the family on an outage.
			err = auth.ErrLDAPTransient
		default:
			err = s.Pilot.Policy.RenewDirectoryIdentity(r.Context(), session.SessionID, identity)
			if err != nil && !errors.Is(err, auth.ErrInvalidCredentials) {
				clusterRequestError(w, 503, "could not verify directory identity")
				return nil, time.Time{}, "", err
			}
		}
	}
	switch {
	case err == nil:
		// Fresh identity — adopt the revalidated groups and stamp a new
		// high-water mark on the successor session.
		return user, time.Now(), "", nil

	case errors.Is(err, auth.ErrLDAPTransient):
		if s.Pilot != nil {
			clusterRequestError(w, 503, "directory unavailable, retry refresh")
			return nil, time.Time{}, "", err
		}
		// Bounded grace: allow last-known identity only if the most
		// recent successful revalidation is within ldapGracePeriod.
		// session.LastRevalidated is preserved on the successor session
		// (see issueTokenPairAt call site) so the grace window shrinks
		// on each refresh during a sustained outage rather than
		// resetting.
		if session.CachedUser == nil || session.LastRevalidated.IsZero() ||
			time.Since(session.LastRevalidated) > ldapGracePeriod {
			s.Logger.Warn("LDAP revalidation transient — outside grace window, restoring session for retry",
				"providerID", providerID, "err", err,
				"lastRevalidated", session.LastRevalidated)
			// Restore the original session: the outage is transient by
			// classification, so the client should be able to retry
			// once LDAP recovers. Without Restore the client would be
			// forced to re-authenticate even though no identity change
			// happened. The stale LastRevalidated stays put, so retries
			// during the same outage keep failing through this branch.
			if s.Pilot == nil {
				s.Sessions.Restore(session)
			}
			s.writeLDAPRefreshFailure(w, r, username, providerID,
				"LDAP unavailable outside grace window",
				"ldap unavailable, please retry")
			return nil, time.Time{}, "", err
		}
		s.Logger.Warn("LDAP revalidation transient — reusing cached identity within grace window",
			"providerID", providerID, "err", err,
			"lastRevalidated", session.LastRevalidated)
		// Preserve the original LastRevalidated so successor sessions
		// keep shrinking the grace window, not resetting it. Signal the
		// grace event to the caller's final audit emit via the returned
		// auditDetail string.
		return session.CachedUser, session.LastRevalidated,
			"LDAP revalidation transient — grace-window fallback", nil

	default:
		// Definitive rejection — user genuinely gone from the directory.
		if s.Pilot != nil {
			if _, revokeErr := s.readRefresh(r, session.Token, true); revokeErr != nil && !errors.Is(revokeErr, auth.ErrSessionNotFound) {
				clusterRequestError(w, 503, "session revocation temporarily unavailable")
				return nil, time.Time{}, "", revokeErr
			}
		}
		s.Logger.Info("LDAP revalidation rejected user", "providerID", providerID, "user", username, "err", err)
		s.writeLDAPRefreshFailure(w, r, username, providerID, "user no longer authorised", "user no longer authorised")
		return nil, time.Time{}, "", err
	}
}

// writeLDAPRefreshFailure centralises the 401 + audit emit for the
// failure branches of revalidateLDAPSession so the caller can keep its
// switch statement focused on the control flow. The username argument
// is the auth.User.Username on the soon-to-be-discarded session — used
// to attribute audit rows to a real account rather than the empty
// string.
func (s *Server) writeLDAPRefreshFailure(w http.ResponseWriter, r *http.Request, username, providerID, detail, userMessage string) {
	entry := s.newAuditEntry(r, username, audit.ActionRefresh, audit.ResultFailure)
	if providerID != "" {
		entry.Detail = "LDAP " + providerID + ": " + detail
	} else {
		entry.Detail = "LDAP refresh: " + detail
	}
	s.AuditLogger.Log(r.Context(), entry)
	writeJSON(w, http.StatusUnauthorized, api.Response{
		Error: &api.APIError{Code: 401, Message: userMessage},
	})
}

// handleLogout invalidates the caller's refresh token: the refresh_token
// cookie (web) or, without one, the "refreshToken" body field (mobile, which
// has no cookie). The route runs outside the auth middleware, so the audit
// row names the user the ended session belonged to.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	var token string
	if cookie, err := r.Cookie("refresh_token"); err == nil {
		token = cookie.Value
	} else {
		var body struct {
			RefreshToken string `json:"refreshToken"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
		_ = json.NewDecoder(r.Body).Decode(&body) // no body: nothing to end
		token = body.RefreshToken
	}

	username := ""
	if token != "" {
		// Rotate removes the refresh session (as Revoke would) and hands
		// back its session id, so the session's step-up window ends too.
		session, err := s.readRefresh(r, token, true)
		if s.Pilot != nil && err != nil && !errors.Is(err, auth.ErrSessionNotFound) {
			clusterRequestError(w, http.StatusServiceUnavailable, "logout temporarily unavailable")
			return
		}
		if err == nil {
			if session.SessionID != "" {
				if gerr := s.StepUpGrants.Revoke(r.Context(), session.SessionID); gerr != nil {
					s.Logger.Error("ending step-up window on logout", "error", gerr)
				}
				if s.AI != nil && s.AI.Investigations != nil {
					s.AI.Investigations.SignOut(r.Context(), session.UserID, session.SessionID)
				}
			}
			username = s.sessionUsername(session)
		}
	}

	s.setRefreshCookie(w, "", -1)
	s.setGrafanaProxyCookie(w, "", -1)

	if username != "" {
		s.AuditLogger.Log(r.Context(), s.newAuditEntry(r, username, audit.ActionLogout, audit.ResultSuccess))
	}

	writeJSON(w, http.StatusOK, api.Response{Data: map[string]string{"status": "logged out"}})
}

// sessionUsername is the username of a refresh session's user, or "" when
// it can no longer be resolved.
func (s *Server) sessionUsername(session *auth.RefreshSession) string {
	if session.CachedUser != nil {
		return session.CachedUser.Username
	}
	if u, err := s.AuthRegistry.GetUserByID(session.Provider, session.UserID); err == nil {
		return u.Username
	}
	return ""
}

// authProvidersMetadata is the metadata of GET /auth/providers. It carries
// install-wide sign-in facts next to the provider list, because data stays a
// bare array: installed mobile builds decode it as a list.
type authProvidersMetadata struct {
	Total             int  `json:"total"`
	PasskeysAvailable bool `json:"passkeysAvailable"`
}

// handleAuthProviders returns the configured auth providers and whether
// passkeys work on this install right now (a hostname is in force). The
// sign-in page must load even when the saved hostname cannot be read, so a
// failed read is logged and reported as unavailable: the password form
// still works.
func (s *Server) handleAuthProviders(w http.ResponseWriter, r *http.Request) {
	providers := s.AuthRegistry.ListProviders()
	passkeysAvailable, err := s.passkeysOn(r.Context())
	if err != nil {
		s.Logger.Warn("reading the passkey hostname for the providers list", "error", err)
	}
	writeJSON(w, http.StatusOK, struct {
		Data     []auth.ProviderInfo   `json:"data"`
		Metadata authProvidersMetadata `json:"metadata"`
	}{
		Data: providers,
		Metadata: authProvidersMetadata{
			Total:             len(providers),
			PasskeysAvailable: passkeysAvailable,
		},
	})
}

// handleOIDCLogin initiates an OIDC authorization flow by redirecting to the provider.
func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	providerID := chi.URLParam(r, "providerID")

	provider, ok := s.AuthRegistry.GetOIDC(providerID)
	if !ok {
		writeJSON(w, http.StatusNotFound, api.Response{
			Error: &api.APIError{Code: 404, Message: "unknown OIDC provider"},
		})
		return
	}

	redirectURL, err := provider.LoginRedirect()
	if err != nil {
		s.Logger.Error("failed to generate OIDC login redirect", "error", err, "provider", providerID)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to initiate login"},
		})
		return
	}

	http.Redirect(w, r, redirectURL, http.StatusFound)
}

// handleOIDCCallback handles the OIDC authorization code callback.
// It exchanges the code for tokens, verifies the ID token, maps claims,
// issues a k8sCenter JWT, and redirects to the frontend.
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	providerID := chi.URLParam(r, "providerID")

	// Check for OIDC error response
	if errMsg := r.URL.Query().Get("error"); errMsg != "" {
		desc := r.URL.Query().Get("error_description")
		s.Logger.Warn("OIDC callback error", "provider", providerID, "error", errMsg, "description", desc)
		entry := s.newAuditEntry(r, "", audit.ActionLogin, audit.ResultFailure)
		entry.Detail = "OIDC error: " + errMsg
		s.AuditLogger.Log(r.Context(), entry)
		// Redirect to login with error
		http.Redirect(w, r, "/login?error=oidc_failed", http.StatusFound)
		return
	}

	stateParam := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")

	if stateParam == "" || code == "" {
		http.Redirect(w, r, "/login?error=invalid_request", http.StatusFound)
		return
	}

	// Consume flow state (validates and deletes — single use)
	flowState, err := s.OIDCStateStore.Consume(stateParam)
	if err != nil {
		entry := s.newAuditEntry(r, "", audit.ActionLogin, audit.ResultFailure)
		entry.Detail = "OIDC state validation failed"
		s.AuditLogger.Log(r.Context(), entry)
		http.Redirect(w, r, "/login?error=invalid_state", http.StatusFound)
		return
	}

	// Verify the provider matches
	if flowState.ProviderID != providerID {
		entry := s.newAuditEntry(r, "", audit.ActionLogin, audit.ResultFailure)
		entry.Detail = "OIDC provider mismatch"
		s.AuditLogger.Log(r.Context(), entry)
		http.Redirect(w, r, "/login?error=provider_mismatch", http.StatusFound)
		return
	}

	provider, ok := s.AuthRegistry.GetOIDC(providerID)
	if !ok {
		http.Redirect(w, r, "/login?error=unknown_provider", http.StatusFound)
		return
	}

	user, err := provider.HandleCallback(r.Context(), code, flowState)
	if err != nil {
		s.Logger.Error("OIDC callback failed", "error", err, "provider", providerID)
		entry := s.newAuditEntry(r, "", audit.ActionLogin, audit.ResultFailure)
		entry.Detail = "OIDC authentication failed"
		s.AuditLogger.Log(r.Context(), entry)
		http.Redirect(w, r, "/login?error=auth_failed", http.StatusFound)
		return
	}

	// Issue k8sCenter JWT + refresh cookie (web redirect flow → cookie-mode)
	accessToken, _, err := s.issueTokenPair(w, user, true /* cookieMode */)
	if err != nil {
		s.Logger.Error("failed to issue tokens after OIDC callback", "error", err)
		http.Redirect(w, r, "/login?error=token_failed", http.StatusFound)
		return
	}

	s.AuditLogger.Log(r.Context(), s.newAuditEntry(r, user.Username, audit.ActionLogin, audit.ResultSuccess))

	// Set the access token in a short-lived httpOnly cookie for the frontend to pick up.
	// The frontend callback page reads this cookie via a BFF endpoint, stores the token
	// in memory, and clears the cookie. This avoids exposing the token in URL fragments.
	http.SetCookie(w, &http.Cookie{
		Name:     "oidc_access_token",
		Value:    accessToken,
		Path:     "/api/auth/oidc-token-exchange",
		HttpOnly: true,
		Secure:   !s.Config.Dev,
		SameSite: http.SameSiteLaxMode, // Lax to allow cross-origin OIDC redirect
		MaxAge:   60,                   // 60 seconds — just long enough for the redirect
	})

	// Redirect to the frontend OIDC callback page
	http.Redirect(w, r, "/auth/callback", http.StatusFound)
}

// handleAuthMe returns the authenticated user's info and RBAC summary.
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: 401, Message: "not authenticated"},
		})
		return
	}

	// An enroll-only session (passkey plan KTD14) learns who it is and that
	// it must register a passkey, and nothing about the cluster.
	if user.Scope == auth.ScopeEnroll {
		writeJSON(w, http.StatusOK, api.Response{
			Data: map[string]any{"user": user, "rbac": nil, "scope": user.Scope},
		})
		return
	}

	// If ?namespace= is specified, return permissions for that namespace only (+ cluster-scoped).
	// This is the fast path for frontend permission gating (2 API calls instead of N).
	var summary *auth.RBACSummary
	if ns := r.URL.Query().Get("namespace"); ns != "" {
		// Validate namespace — prevent arbitrary strings hitting the k8s API
		if len(ns) > 63 || !isValidDNSLabel(ns) {
			writeJSON(w, http.StatusBadRequest, api.Response{
				Error: &api.APIError{Code: 400, Message: "invalid namespace"},
			})
			return
		}
		var err error
		summary, err = s.RBACChecker.GetNamespacePermissions(r.Context(), user, ns)
		if err != nil {
			s.Logger.Error("failed to get namespace RBAC permissions", "error", err, "user", user.Username, "namespace", ns)
			writeJSON(w, http.StatusInternalServerError, api.Response{
				Error: &api.APIError{Code: 500, Message: "failed to get RBAC summary"},
			})
			return
		}
	} else {
		nsList, err := s.Informers.Factory().Core().V1().Namespaces().Lister().List(labels.Everything())
		if err != nil {
			s.Logger.Error("failed to list namespaces for RBAC summary", "error", err)
			writeJSON(w, http.StatusInternalServerError, api.Response{
				Error: &api.APIError{Code: 500, Message: "failed to get RBAC summary"},
			})
			return
		}

		namespaces := make([]string, len(nsList))
		for i, ns := range nsList {
			namespaces[i] = ns.Name
		}

		summary, err = s.RBACChecker.GetSummary(r.Context(), user, namespaces)
		if err != nil {
			s.Logger.Error("failed to get RBAC summary", "error", err, "user", user.Username)
			writeJSON(w, http.StatusInternalServerError, api.Response{
				Error: &api.APIError{Code: 500, Message: "failed to get RBAC summary"},
			})
			return
		}
	}

	writeJSON(w, http.StatusOK, api.Response{
		Data: map[string]any{
			// Expose the installation switch to navigation only on a full
			// session. Keep the principal and token claims unchanged.
			"user": struct {
				*auth.User
				AIEnabled bool `json:"aiEnabled,omitempty"`
			}{user, s.Config != nil && s.Config.AI.Enabled},
			"rbac": summary,
		},
	})
}
