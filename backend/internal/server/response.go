package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// dnsLabelRegex matches valid RFC 1123 DNS labels (used for namespace validation).
var dnsLabelRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9\-]{0,61}[a-z0-9])?$`)

// isValidDNSLabel checks whether s is a valid RFC 1123 DNS label.
func isValidDNSLabel(s string) bool {
	return dnsLabelRegex.MatchString(s)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to encode JSON response", "error", err)
	}
}

// setRefreshCookie sets (or clears) the refresh token httpOnly cookie.
func (s *Server) setRefreshCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     "refresh_token",
		Value:    value,
		Path:     "/api/v1/auth",
		HttpOnly: true,
		Secure:   !s.Config.Dev,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	})
}

// grafanaProxyCookieName is the access-token cookie the Grafana reverse-proxy
// authenticates with. It is scoped to the proxy path so it is sent ONLY on
// proxy requests (not every API call), and read by middleware.AuthCookieOrBearer.
const grafanaProxyCookieName = "grafana_proxy_token"

// grafanaProxyPathPrefix is the proxy route path relative to the /api/v1 group.
// Single source of truth shared by the cookie scope and the route registration
// (registerGrafanaProxyRoute) so the two cannot drift — a mismatch would scope
// the cookie to the wrong path and silently break browser-loaded dashboards.
const grafanaProxyPathPrefix = "/monitoring/grafana/proxy"

// grafanaProxyCookiePath scopes the cookie to the Grafana proxy subtree.
const grafanaProxyCookiePath = "/api/v1" + grafanaProxyPathPrefix

// setGrafanaProxyCookie sets (or clears, when value is empty) the path-scoped
// httpOnly access-token cookie that lets same-origin browser navigations /
// iframes load the proxied Grafana dashboard and its sub-resources — which
// cannot carry the Authorization: Bearer header. The value is the same access
// token used as a Bearer elsewhere, scoped to the proxy path and bounded to the
// access-token lifetime; it is set on every cookie-mode token issue (login,
// refresh, OIDC web callback) and cleared on logout.
//
// SameSite=Strict (matching the refresh cookie): the dashboards page opens the
// proxy as a SAME-ORIGIN top-level navigation (and any embed is same-origin),
// both of which send Strict cookies — so the legitimate flow is unaffected,
// while cross-site-initiated requests get no cookie, closing the CSRF surface
// on this admin-gated, privileged-token-injecting proxy.
func (s *Server) setGrafanaProxyCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     grafanaProxyCookieName,
		Value:    value,
		Path:     grafanaProxyCookiePath,
		HttpOnly: true,
		Secure:   !s.Config.Dev,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   maxAge,
	})
}

// newAuditEntry creates an audit entry pre-filled with common fields.
//
// SourceIP is set from r.RemoteAddr (which chi's RealIP may have rewritten
// from X-Forwarded-For/X-Real-IP headers — useful for the logical client IP
// behind a trusted load-balancer).
//
// ConnectionIP is set from the socket-level peer captured by
// CaptureSocketPeer before RealIP ran. This is the ground-truth TCP peer
// and cannot be spoofed by header injection. It is omitted when empty
// (e.g., in tests that don't route through the full middleware stack).
// See Finding #1+#8, ce-code-review 2026-05-22.
func (s *Server) newAuditEntry(r *http.Request, username string, action audit.Action, result audit.Result) audit.Entry {
	return audit.Entry{
		Timestamp:    time.Now(),
		ClusterID:    s.Config.ClusterID,
		User:         username,
		SourceIP:     r.RemoteAddr,
		ConnectionIP: middleware.SocketPeerFromContext(r.Context()),
		Action:       action,
		Result:       result,
	}
}

// issueTokenPair creates a new access + refresh token pair, stores the
// session, and conditionally sets the refresh cookie. Returns the access
// token and the raw refresh token.
//
// cookieMode=true (web flow): sets the refresh_token httpOnly cookie.
// cookieMode=false (body-mode flow): no cookie is set; the caller MUST
// echo the refresh token in the JSON response body. This is a wire-format
// difference from the cookie-mode path — body-mode responses do NOT
// include a Set-Cookie header — and mobile clients cannot persist refresh
// tokens any other way because in-app browsers don't share their cookie
// jar with the embedded Dio client.
//
// OIDC-sourced sessions get a shorter refresh TTL ([auth.OIDCRefreshTokenLifetime]).
// The shorter window propagates IdP revocation (account disabled, group
// removed) within the hour rather than the standard 7-day window — see
// the constant's doc comment for the rationale.
//
// Each call starts a new sign-in session with a fresh session id. Refresh,
// which continues an existing session, calls [Server.issueTokenPairAt].
func (s *Server) issueTokenPair(w http.ResponseWriter, user *auth.User, cookieMode bool) (string, string, error) {
	return s.startObservedSession(w, user, cookieMode, "")
}

// issueSignInTokens is [Server.issueTokenPair] for a sign-in that read the
// account's session epoch before verifying its credential: the new session
// starts at that epoch rather than one read now, so a sign-in-method change
// that commits between the verification and this call ends the new session
// like every other (KTD6).
func (s *Server) issueSignInTokens(w http.ResponseWriter, user *auth.User, cookieMode bool, epoch int64) (string, string, error) {
	sessionID, err := auth.NewSessionID()
	if err != nil {
		return "", "", err
	}
	if s.TokenValidator != nil {
		// Any epoch this process cached is no newer than the store's; drop
		// it so the next check reads a change that raced this sign-in.
		s.TokenValidator.InvalidateEpoch(user.ID)
	}
	minted := *user
	minted.SessionEpoch = epoch
	return s.startObservedSession(w, &minted, cookieMode, sessionID)
}

// issueTokenPairAt is the lower-level variant of [Server.issueTokenPair]
// that stamps a caller-supplied LastRevalidated time on the new session.
// The refresh handler's LDAP path uses this to preserve the original
// revalidation timestamp when falling back to last-known identity
// during a transient LDAP outage — bounding how long a sustained
// outage can extend access for a user whose identity was revoked while
// LDAP was down (audit finding P2-3, 2026-05-22).
//
// Every other caller goes through issueTokenPair, which passes
// time.Now() — the LastRevalidated field is unused for non-LDAP
// providers and the timestamp is harmless extra metadata.
//
// sessionID continues an existing sign-in session: refresh passes the
// rotated session's id so the access token's "sid" claim, and anything
// keyed to it (step-up grants), survives rotation. An empty sessionID
// starts a new session with a fresh id.
//
// The session scope (passkey plan KTD14) is decided afresh for every token,
// by sessionScope: a refresh downgrades a session minted before the
// require-passkeys policy was turned on, and the tokens re-minted after an
// enroll-only user's first passkey are a full session.
//
// The session epoch (passkey plan KTD6) is read for a local user's new
// sign-in, uncached, so a sign-out that just happened elsewhere is not
// missed. A refresh keeps the epoch its session was signed in at
// (user.SessionEpoch, set by the refresh handler after its epoch check), so
// a bump that races the refresh still ends the new tokens.
func (s *Server) issueTokenPairAt(w http.ResponseWriter, user *auth.User, cookieMode bool, lastRevalidated time.Time, sessionID string) (string, string, error) {
	return s.publishSession(w, user, cookieMode, lastRevalidated, sessionID, nil)
}

func (s *Server) publishSession(w http.ResponseWriter, user *auth.User, cookieMode bool, lastRevalidated time.Time, sessionID string, previous *auth.RefreshSession) (string, string, error) {
	// Mint from a copy so the caller's User (possibly a session's
	// CachedUser) is not mutated.
	tokenUser := *user
	if sessionID == "" {
		var err error
		if sessionID, err = auth.NewSessionID(); err != nil {
			return "", "", err
		}
		tokenUser.SessionEpoch = 0
		if user.Provider == "local" && s.TokenValidator != nil {
			s.TokenValidator.InvalidateEpoch(user.ID)
			if tokenUser.SessionEpoch, err = s.TokenValidator.CurrentEpoch(context.Background(), user.ID); err != nil {
				return "", "", fmt.Errorf("reading session epoch: %w", err)
			}
		}
	}
	tokenUser.SessionID = sessionID
	scopeCtx, cancel := context.WithTimeout(context.Background(), sessionScopeTimeout)
	scope, err := s.sessionScope(scopeCtx, user)
	cancel()
	if err != nil {
		return "", "", err
	}
	tokenUser.Scope = scope
	accessToken, err := s.TokenManager.IssueAccessToken(&tokenUser)
	if err != nil {
		return "", "", err
	}

	refreshToken, err := auth.GenerateRefreshToken()
	if err != nil {
		return "", "", err
	}

	refreshLifetime := auth.RefreshLifetimeFor(user.Provider)

	session := auth.RefreshSession{
		Token:           refreshToken,
		UserID:          user.ID,
		Provider:        user.Provider,
		SessionID:       sessionID,
		SessionEpoch:    tokenUser.SessionEpoch,
		ExpiresAt:       time.Now().Add(refreshLifetime),
		LastRevalidated: lastRevalidated,
	}
	// Cache user data for non-local providers (OIDC has no local store,
	// LDAP needs a baseline last-known identity for the grace-window
	// fallback if revalidation hits a transient LDAP outage on refresh).
	// Local users are looked up by ID from the in-memory store instead.
	if user.Provider != "local" {
		session.CachedUser = user
	}
	if s.Pilot != nil {
		ctx, cancel := context.WithTimeout(context.Background(), sessionScopeTimeout)
		defer cancel()
		if err := s.Pilot.Policy.SaveAccessSession(ctx, session, previous); err != nil {
			return "", "", err
		}
	} else {
		s.Sessions.Store(session)
	}

	if cookieMode {
		s.setRefreshCookie(w, refreshToken, int(refreshLifetime.Seconds()))
		// Path-scoped access-token cookie so browser-loaded Grafana proxy
		// requests (which can't send the Bearer header) authenticate. Bounded
		// to the access-token lifetime; refreshed on every /auth/refresh.
		s.setGrafanaProxyCookie(w, accessToken, int(auth.AccessTokenLifetime.Seconds()))
	}

	return accessToken, refreshToken, nil
}

// PasskeyPolicySource reads the require-passkeys policy (passkey plan
// KTD14); *store.SettingsService implements it.
type PasskeyPolicySource interface {
	RequirePasskeys(ctx context.Context) (bool, error)
}

// passkeyHostname returns the relying party passkeys use right now: the
// deployment preset, or the hostname an admin saved. It is
// passkey.ErrNotConfigured while there is neither (or no passkey service);
// any other error means the saved hostname could not be read.
func (s *Server) passkeyHostname(ctx context.Context) (passkey.Config, error) {
	if s.Passkeys == nil {
		return passkey.Config{}, passkey.ErrNotConfigured
	}
	return s.Passkeys.Hostnames().Current(ctx)
}

// passkeysOn reports whether passkeys work on this server right now: a
// hostname is in force. Passkeys are always on; only the hostname browsers
// bind them to can be missing. Every passkey decision (user creation,
// password resets, the require-passkeys policy, the providers metadata, and
// through passkeysInForce session scopes and step-up) asks this one
// question, so they cannot disagree. An error means the saved hostname could
// not be read or is invalid; callers that would change an account on the
// answer refuse rather than guess.
func (s *Server) passkeysOn(ctx context.Context) (bool, error) {
	_, err := s.passkeyHostname(ctx)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, passkey.ErrNotConfigured):
		return false, nil
	default:
		return false, err
	}
}

// passkeysInForce is passkeysOn for the two decisions that only ask whether
// a passkey could verify right now: which methods a step-up offers and
// whether a session is enroll-only. A saved hostname that fails validation
// (edited outside k8sCenter) is in force nowhere, so it answers false, as no
// hostname does: a local admin then steps up with a password and gets a full
// session, so the hostname can be corrected under Settings and recover-admin's
// one-time password signs in. Ceremonies still refuse it with 503, and the
// decisions that change an account (password resets, user creation) keep
// passkeysOn, which refuses rather than guess.
func (s *Server) passkeysInForce(ctx context.Context) (bool, error) {
	on, err := s.passkeysOn(ctx)
	if errors.Is(err, passkey.ErrSavedHostnameInvalid) {
		s.Logger.Warn("passkeys are off: the saved passkey hostname is not valid; correct it under Settings > Authentication", "error", err)
		return false, nil
	}
	return on, err
}

// writePasskeysUnreadable answers 503 when whether passkeys are set up
// could not be read. Nothing is changed on a guess.
func (s *Server) writePasskeysUnreadable(w http.ResponseWriter, err error) {
	s.Logger.Error("reading the passkey hostname", "error", err)
	writeJSON(w, http.StatusServiceUnavailable, api.Response{
		Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not check whether passkeys are set up; try again"},
	})
}

// sessionScopeTimeout bounds the policy and passkey reads for one token.
const sessionScopeTimeout = 5 * time.Second

// sessionScope is the scope of a session minted for user now (passkey plan
// KTD14): enroll-only for a local account with no passkey, which signs in
// with a password, while passkeys are available and the require-passkeys
// policy is on; otherwise a full session. A read that fails is an error,
// never a full session.
func (s *Server) sessionScope(ctx context.Context, user *auth.User) (string, error) {
	if user.Provider != "local" || s.PasskeyPolicy == nil || s.Passkeys == nil {
		return "", nil
	}
	on, err := s.PasskeyPolicy.RequirePasskeys(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the require-passkeys policy: %w", err)
	}
	if !on {
		return "", nil
	}
	// A policy left on while no hostname is in force (none saved, or the
	// saved one is invalid) has no effect: no one could enroll.
	available, err := s.passkeysInForce(ctx)
	if err != nil {
		return "", fmt.Errorf("reading the passkey hostname: %w", err)
	}
	if !available {
		return "", nil
	}
	creds, err := s.Passkeys.Passkeys(ctx, user.ID)
	if err != nil {
		return "", fmt.Errorf("listing the account's passkeys: %w", err)
	}
	if len(creds) > 0 {
		return "", nil
	}
	return auth.ScopeEnroll, nil
}
