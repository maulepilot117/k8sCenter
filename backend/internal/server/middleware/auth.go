package middleware

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// Auth returns middleware that validates JWT Bearer tokens through v, the
// one token check (passkey plan KTD21), so a local session signed out by a
// session-epoch bump is refused here too. Apply this only to route groups
// that require authentication — public routes should be registered outside
// this middleware group.
func Auth(v *auth.TokenValidator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			header := r.Header.Get("Authorization")
			if header == "" {
				writeAuthError(w, http.StatusUnauthorized, "missing authorization header")
				return
			}

			token, found := strings.CutPrefix(header, "Bearer ")
			if !found || token == "" {
				writeAuthError(w, http.StatusUnauthorized, "invalid authorization header format")
				return
			}

			validateAndInjectUser(v, token, w, r, next)
		})
	}
}

// validateAndInjectUser validates an access token, places the resolved user in
// the request context, and calls next — the shared tail of Auth and
// AuthCookieOrBearer. On an invalid, expired or signed-out token it writes a
// 401 and does not call next. When the session epoch cannot be read it
// writes a 503 instead, so a database blip does not send every client back
// to the sign-in page.
func validateAndInjectUser(v *auth.TokenValidator, token string, w http.ResponseWriter, r *http.Request, next http.Handler) {
	_, user, err := v.Validate(r.Context(), token)
	if errors.Is(err, auth.ErrSessionCheckUnavailable) {
		writeAuthError(w, http.StatusServiceUnavailable, "session check unavailable, try again")
		return
	}
	if err != nil {
		writeAuthError(w, http.StatusUnauthorized, "invalid or expired token")
		return
	}
	ctx := auth.ContextWithUser(r.Context(), user)
	next.ServeHTTP(w, r.WithContext(ctx))
}

// AuthCookieOrBearer returns middleware that validates a JWT access token taken
// from EITHER the Authorization: Bearer header OR a named cookie (header wins
// when both are present).
//
// This exists for browser-navigable, embeddable endpoints — specifically the
// Grafana reverse-proxy. A Grafana dashboard is opened as a top-level
// navigation / iframe and then pulls dozens of sub-resources (JS, CSS, API)
// back through the same proxy path. None of those requests carry the
// Authorization header the JS fetch client injects, so plain Bearer auth
// (see Auth) makes the proxy unreachable from the browser. A path-scoped,
// httpOnly cookie is sent automatically on every same-origin request to the
// proxy path, authenticating the whole set. The cookie carries the same access
// token used as a Bearer elsewhere — no additional privilege — and is set by
// the auth handlers (see setGrafanaProxyCookie) scoped to the proxy path only.
func AuthCookieOrBearer(v *auth.TokenValidator, cookieName string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var token string
			if header := r.Header.Get("Authorization"); header != "" {
				t, found := strings.CutPrefix(header, "Bearer ")
				if !found || t == "" {
					writeAuthError(w, http.StatusUnauthorized, "invalid authorization header format")
					return
				}
				token = t
			} else if c, err := r.Cookie(cookieName); err == nil && c.Value != "" {
				token = c.Value
			} else {
				writeAuthError(w, http.StatusUnauthorized, "missing authorization")
				return
			}

			validateAndInjectUser(v, token, w, r, next)
		})
	}
}

// CSRF returns middleware that requires the X-Requested-With header on
// state-changing requests (POST, PUT, PATCH, DELETE).
// This prevents CSRF attacks since browsers won't add custom headers in cross-origin requests.
func CSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			if r.Header.Get("X-Requested-With") == "" {
				writeAuthError(w, http.StatusForbidden, "missing X-Requested-With header")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAdmin returns middleware that restricts access to users with the "admin" role.
// Must be applied after Auth middleware (requires user in context).
func RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := auth.UserFromContext(r.Context())
		if !ok {
			writeAuthError(w, http.StatusUnauthorized, "not authenticated")
			return
		}
		if !auth.IsAdmin(user) {
			writeAuthError(w, http.StatusForbidden, "admin access required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeAuthError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	resp := api.Response{
		Error: &api.APIError{
			Code:    status,
			Message: message,
		},
	}
	json.NewEncoder(w).Encode(resp)
}
