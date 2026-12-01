package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// OIDC step-up (passkey plan U4, KTD9). An OIDC user opens a step-up window
// by signing in at their IdP again, normally in a popup so the page they
// were on keeps its state. The start endpoint returns the authorization URL
// and sets a binder cookie; the shared OIDC callback routes step-up flows
// here by flow kind, writes the grant and never mints a session.

// stepUpBinderCookie carries the random binder that ties a step-up flow to
// the browser that started it.
const stepUpBinderCookie = "kc_stepup_binder"

// maxReturnPathLen bounds a full-redirect step-up's return path.
const maxReturnPathLen = 2048

// stepUpCloseScript closes the popup after a successful step-up. The dialog
// that opened it learns of success by polling GET /auth/stepup, never from a
// message sent by this page.
const stepUpCloseScript = "window.close()"

// stepUpPageCSP allows only the close script on the callback's result page.
var stepUpPageCSP = func() string {
	sum := sha256.Sum256([]byte(stepUpCloseScript))
	return "default-src 'none'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) +
		"'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
}()

// oidcProviderIDOf returns the provider id an OIDC user's id names
// ("oidc:<providerID>:<subject>").
func oidcProviderIDOf(u *auth.User) (string, bool) {
	parts := strings.SplitN(u.ID, ":", 3)
	if u.Provider != "oidc" || len(parts) != 3 || parts[0] != "oidc" || parts[1] == "" || parts[2] == "" {
		return "", false
	}
	return parts[1], true
}

// oidcCallbackPath is the callback path for a provider, which the binder
// cookie is scoped to.
func oidcCallbackPath(providerID string) string {
	return "/api/v1/auth/oidc/" + providerID + "/callback"
}

// safeReturnPath returns p when it is a same-origin path, and "/" otherwise.
// It refuses absolute URLs, protocol-relative forms ("//host", "/\host"),
// and control characters, which browsers strip (so "/\t/host" would become
// "//host").
func safeReturnPath(p string) string {
	if p == "" || len(p) > maxReturnPathLen || p[0] != '/' {
		return "/"
	}
	if len(p) > 1 && (p[1] == '/' || p[1] == '\\') {
		return "/"
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f {
			return "/"
		}
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return "/"
	}
	return p
}

// handleStepUpOIDCStart starts an OIDC step-up flow for the caller's sign-in
// session and returns the IdP authorization URL. The body is optional:
// {"redirect": true, "returnPath": "/x"} asks for a full-page redirect (the
// popup was blocked), sending the browser back to returnPath afterwards.
// Starts count against the caller's step-up allowance (KTD10).
func (s *Server) handleStepUpOIDCStart(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
		return
	}
	providerID, isOIDC := oidcProviderIDOf(user)
	var provider *auth.OIDCProvider
	if isOIDC {
		provider, isOIDC = s.AuthRegistry.GetOIDC(providerID)
	}
	if !isOIDC {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{
				Code:    http.StatusBadRequest,
				Message: "this account cannot confirm its identity with an identity provider",
				Reason:  "step_up_method_unavailable",
				Extra:   map[string]any{"methods": stepUpMethods(user)},
			},
		})
		return
	}
	if user.SessionID == "" {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "sign in again to continue"},
		})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var body struct {
		Redirect   bool   `json:"redirect"`
		ReturnPath string `json:"returnPath"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "invalid request body"},
		})
		return
	}

	if s.accountThrottle(w, r, "stepup", user.Provider+":"+user.ID, audit.ActionStepUp) {
		return
	}

	returnPath := ""
	if body.Redirect {
		returnPath = safeReturnPath(body.ReturnPath)
	}
	authURL, binder, err := provider.StepUpRedirect(user.SessionID, user.ID, returnPath)
	if err != nil {
		s.Logger.Error("starting OIDC step-up", "error", err, "provider", providerID)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "could not start identity confirmation"},
		})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     stepUpBinderCookie,
		Value:    binder,
		Path:     oidcCallbackPath(providerID),
		MaxAge:   int(auth.OIDCStateTTL.Seconds()),
		HttpOnly: true,
		Secure:   !s.Config.Dev,
		SameSite: http.SameSiteLaxMode, // sent on the IdP's top-level redirect back
	})
	writeJSON(w, http.StatusOK, api.Response{Data: map[string]string{"authorizationUrl": authURL}})
}

// routeOIDCCallback sends step-up flows to the step-up callback and
// everything else (sign-in flows, unknown states) to login. Only login is
// behind the shared per-IP sign-in limiter: step-up attempts are already
// counted per user when the flow starts, and must not spend the sign-in
// allowance (R29), which behind the frontend proxy is one bucket for every
// browser.
func (s *Server) routeOIDCCallback(login http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if kind, ok := s.OIDCStateStore.PeekKind(r.URL.Query().Get("state")); ok && kind == auth.OIDCFlowStepUp {
			s.handleOIDCStepUpCallback(w, r)
			return
		}
		login.ServeHTTP(w, r)
	}
}

// handleOIDCStepUpCallback finishes a step-up flow: it checks the flow, the
// binder cookie and the IdP's answer (KTD9), writes the grant and shows the
// result. It never mints a session.
func (s *Server) handleOIDCStepUpCallback(w http.ResponseWriter, r *http.Request) {
	providerID := chi.URLParam(r, "providerID")
	q := r.URL.Query()

	flow, err := s.OIDCStateStore.Consume(q.Get("state"))
	if err != nil || flow.Kind != auth.OIDCFlowStepUp {
		s.auditStepUpFailure(r, "", "OIDC step-up state invalid or expired")
		s.writeStepUpResult(w, r, nil, false, "This confirmation has expired. Close this window and try again.")
		return
	}

	// The binder is single-use with its flow; clear it whatever happens.
	binder := ""
	if c, err := r.Cookie(stepUpBinderCookie); err == nil {
		binder = c.Value
	}
	http.SetCookie(w, &http.Cookie{
		Name:     stepUpBinderCookie,
		Value:    "",
		Path:     oidcCallbackPath(providerID),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   !s.Config.Dev,
		SameSite: http.SameSiteLaxMode,
	})

	if errMsg := q.Get("error"); errMsg != "" {
		s.auditStepUpFailure(r, flow.Subject, "OIDC error: "+errMsg)
		s.writeStepUpResult(w, r, flow, false, "Your identity provider did not confirm your identity.")
		return
	}
	provider, ok := s.AuthRegistry.GetOIDC(providerID)
	if !ok || flow.ProviderID != providerID || q.Get("code") == "" {
		s.auditStepUpFailure(r, flow.Subject, "OIDC step-up request invalid")
		s.writeStepUpResult(w, r, flow, false, "This confirmation could not be completed. Close this window and try again.")
		return
	}

	user, err := provider.HandleStepUpCallback(r.Context(), q.Get("code"), flow, binder)
	if err != nil {
		detail, message := "OIDC re-verification failed", "Your identity could not be confirmed."
		switch {
		case errors.Is(err, auth.ErrStepUpBinderMismatch):
			detail, message = "OIDC step-up finished in a browser that did not start it", "Finish confirming your identity in the browser where you started."
		case errors.Is(err, auth.ErrStepUpSubjectMismatch):
			detail, message = "OIDC step-up signed in a different account", "You signed in as a different account. Sign in as yourself to continue."
		case errors.Is(err, auth.ErrStepUpAuthTimeMissing), errors.Is(err, auth.ErrStepUpAuthTimeStale):
			detail, message = "OIDC step-up was not a fresh sign-in", "Your identity provider did not ask you to sign in again."
		default:
			s.Logger.Error("OIDC step-up callback failed", "error", err, "provider", providerID)
		}
		s.auditStepUpFailure(r, flow.Subject, detail)
		s.writeStepUpResult(w, r, flow, false, message)
		return
	}

	if _, err := s.StepUpGrants.Grant(r.Context(), flow.SessionID, flow.Subject, auth.StepUpMethodOIDC, auth.StepUpWindow); err != nil {
		s.Logger.Error("opening step-up window", "error", err)
		s.writeStepUpResult(w, r, flow, false, "Your identity was confirmed but could not be recorded. Close this window and try again.")
		return
	}
	entry := s.newAuditEntry(r, user.Username, audit.ActionStepUp, audit.ResultSuccess)
	entry.Detail = "method: " + auth.StepUpMethodOIDC
	s.AuditLogger.Log(r.Context(), entry)
	s.writeStepUpResult(w, r, flow, true, "Identity confirmed. You can close this window.")
}

func (s *Server) auditStepUpFailure(r *http.Request, subject, detail string) {
	entry := s.newAuditEntry(r, subject, audit.ActionStepUp, audit.ResultFailure)
	entry.Detail = detail
	s.AuditLogger.Log(r.Context(), entry)
}

// writeStepUpResult ends a step-up callback. A full-redirect flow returns to
// its stored path with stepup=done or stepup=failed; a popup gets a minimal
// page that closes itself on success and stays open to explain a failure.
func (s *Server) writeStepUpResult(w http.ResponseWriter, r *http.Request, flow *auth.OIDCFlowState, ok bool, message string) {
	w.Header().Set("Cache-Control", "no-store")
	if flow != nil && flow.ReturnPath != "" {
		target, err := url.Parse(safeReturnPath(flow.ReturnPath))
		if err != nil {
			target = &url.URL{Path: "/"}
		}
		values := target.Query()
		if ok {
			values.Set("stepup", "done")
		} else {
			values.Set("stepup", "failed")
		}
		target.RawQuery = values.Encode()
		http.Redirect(w, r, target.String(), http.StatusFound)
		return
	}

	script := ""
	if ok {
		script = "<script>" + stepUpCloseScript + "</script>"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", stepUpPageCSP)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Confirm your identity</title></head><body><p>`+
		html.EscapeString(message)+`</p>`+script+`</body></html>`)
}
