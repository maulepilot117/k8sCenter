package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/gitprovider"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// handleGetAuthSettings returns the current auth configuration (secrets masked).
func (s *Server) handleGetAuthSettings(w http.ResponseWriter, r *http.Request) {
	providers := s.AuthRegistry.ListProviders()
	writeJSON(w, http.StatusOK, api.Response{Data: providers})
}

// handleTestOIDC tests OIDC provider discovery against a given issuer URL.
func (s *Server) handleTestOIDC(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)

	var req struct {
		IssuerURL string `json:"issuerURL"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.IssuerURL == "" {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "issuerURL is required"},
		})
		return
	}

	// Validate scheme (OIDC discovery requires HTTP(S))
	if u, err := url.Parse(req.IssuerURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "issuer URL must use https:// or http://"},
		})
		return
	}
	// Block private/loopback/CGNAT IPs to prevent SSRF
	if err := k8s.ValidateRemoteURL(req.IssuerURL); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid issuer URL: " + err.Error()},
		})
		return
	}

	// Attempt OIDC discovery
	_, err := auth.NewOIDCProvider(r.Context(), auth.OIDCProviderConfig{
		ID:        "test",
		IssuerURL: req.IssuerURL,
		ClientID:  "test-client",
		// RedirectURL not needed for discovery test
		RedirectURL: "http://localhost/callback",
	}, auth.NewOIDCStateStore(), s.Logger)

	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "OIDC discovery failed"},
		})
		return
	}

	writeJSON(w, http.StatusOK, api.Response{
		Data: map[string]string{"status": "ok"},
	})
}

// handleTestLDAP tests LDAP connectivity and service account bind.
func (s *Server) handleTestLDAP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)

	var req struct {
		URL               string `json:"url"`
		BindDN            string `json:"bindDN"`
		BindPassword      string `json:"bindPassword"`
		StartTLS          bool   `json:"startTLS"`
		InsecurePlaintext bool   `json:"insecurePlaintext"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "url is required"},
		})
		return
	}

	// Validate scheme (LDAP connections only)
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "ldap" && u.Scheme != "ldaps") {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "LDAP URL must use ldap:// or ldaps://"},
		})
		return
	}
	// P3-1: refuse to test a plaintext LDAP bind unless the caller
	// explicitly acknowledged the risk. Mirrors the startup gate in
	// config.validate() so the admin UI cannot probe a configuration
	// the running backend would refuse to load.
	if u.Scheme == "ldap" && !req.StartTLS && !req.InsecurePlaintext {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "ldap:// without StartTLS sends credentials in plaintext; set startTLS=true, use ldaps://, or set insecurePlaintext=true to acknowledge the risk"},
		})
		return
	}
	// Block private/loopback/CGNAT IPs to prevent SSRF
	if err := k8s.ValidateRemoteURL(req.URL); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid LDAP URL: " + err.Error()},
		})
		return
	}

	provider := auth.NewLDAPProvider(auth.LDAPProviderConfig{
		ID:                "test",
		URL:               req.URL,
		BindDN:            req.BindDN,
		BindPassword:      req.BindPassword,
		StartTLS:          req.StartTLS,
		InsecurePlaintext: req.InsecurePlaintext,
	}, s.Logger)

	if err := provider.TestConnection(r.Context()); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "LDAP connection test failed"},
		})
		return
	}

	writeJSON(w, http.StatusOK, api.Response{
		Data: map[string]string{"status": "ok"},
	})
}

// validateSettingsURL checks that a URL is http/https and resolves to a
// non-private/non-loopback/non-metadata IP.
//
// Phase 4 of the 2026-05-22 security audit (P2-6) — previous implementation
// only blocked literal-IP loopback/private values, leaving hostnames that
// resolved to those ranges unchecked. Now delegates to k8s.ValidateRemoteURL
// so the same DNS-resolving + fail-closed policy applies everywhere
// user-supplied URLs reach the backend.
// Returns an error message string, or empty string if valid.
func validateSettingsURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "invalid URL: " + raw
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "URL must use http or https scheme"
	}
	if err := k8s.ValidateRemoteURL(raw); err != nil {
		return "URL rejected: " + err.Error()
	}
	return ""
}

// handleGetAppSettings returns the application settings with sensitive fields masked.
// Admin-only — RequireAdmin middleware enforces auth before this handler runs.
func (s *Server) handleGetAppSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.SettingsService.Get(r.Context())
	if err != nil {
		s.Logger.Error("failed to get settings", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to load settings"},
		})
		return
	}

	writeJSON(w, http.StatusOK, api.Response{
		Data: store.MaskedSettings(settings),
	})
}

// handleUpdateAppSettings updates application settings (partial patch).
// Admin-only (RequireAdmin middleware), audit logged.
func (s *Server) handleUpdateAppSettings(w http.ResponseWriter, r *http.Request) {
	// User is guaranteed by RequireAdmin middleware
	user, _ := auth.UserFromContext(r.Context())

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var patch store.AppSettings
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid request body"},
		})
		return
	}

	// Validate URLs to prevent SSRF
	for _, u := range []*string{patch.MonitoringPrometheusURL, patch.MonitoringGrafanaURL} {
		if u != nil {
			if msg := validateSettingsURL(*u); msg != "" {
				writeJSON(w, http.StatusBadRequest, api.Response{
					Error: &api.APIError{Code: 400, Message: msg},
				})
				return
			}
		}
	}

	// Only turning the policy on depends on passkeys being set up, so only
	// that patch reads the hostname.
	passkeysAvailable := false
	if patch.RequirePasskeys != nil && *patch.RequirePasskeys {
		var err error
		if passkeysAvailable, err = s.passkeysOn(r.Context()); err != nil {
			s.writePasskeysUnreadable(w, err)
			return
		}
	}
	if msg := passkeyPolicyRefusal(patch, passkeysAvailable); msg != "" {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: msg},
		})
		return
	}

	if err := s.SettingsService.Update(r.Context(), patch); err != nil {
		s.Logger.Error("failed to update settings", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to update settings"},
		})
		return
	}

	entry := s.newAuditEntry(r, user.Username, audit.ActionUpdate, audit.ResultSuccess)
	entry.ResourceKind = "Settings"
	entry.Detail = settingsAuditDetail(patch)
	s.AuditLogger.Log(r.Context(), entry)

	// If GitHub token was updated, reconfigure the commit enrichment client
	if patch.GitHubToken != nil && s.GitOpsHandler != nil && s.GitOpsHandler.CommitCache != nil {
		if *patch.GitHubToken == "" {
			s.GitOpsHandler.CommitCache.SetGitHubClient(nil)
			s.Logger.Info("git commit enrichment disabled (token cleared)")
		} else {
			ghClient, err := gitprovider.NewGitHubClient(*patch.GitHubToken, "", s.Logger)
			if err != nil {
				s.Logger.Warn("failed to create github client after settings update", "error", err)
			} else {
				s.GitOpsHandler.CommitCache.SetGitHubClient(ghClient)
				s.Logger.Info("git commit enrichment reconfigured")
			}
		}
	}

	// Return updated (masked) settings
	settings, err := s.SettingsService.Get(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, api.Response{Data: map[string]any{"updated": true}})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{
		Data: store.MaskedSettings(settings),
	})
}

// passkeyPolicyRefusal refuses a settings patch that turns the
// require-passkeys policy on while passkeys are unavailable (R2, KTD14):
// no one could enroll, so every password user would be stuck. Turning it
// off is always allowed. A policy left on after passkeys are unconfigured
// has no effect (sessionScope checks availability).
func passkeyPolicyRefusal(patch store.AppSettings, passkeysAvailable bool) string {
	if patch.RequirePasskeys != nil && *patch.RequirePasskeys && !passkeysAvailable {
		return "passkeys are not set up yet, so they cannot be required: save the hostname under Settings > Authentication first"
	}
	return ""
}

// settingsAuditDetail is the audit detail of a settings update; a change
// to the require-passkeys policy is named, since it decides how every
// password user signs in.
func settingsAuditDetail(patch store.AppSettings) string {
	detail := "application settings updated"
	if patch.RequirePasskeys != nil {
		if *patch.RequirePasskeys {
			detail += "; require-passkeys policy turned on"
		} else {
			detail += "; require-passkeys policy turned off"
		}
	}
	return detail
}
