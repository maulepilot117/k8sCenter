package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/kubecenter/kubecenter/internal/config"
	"golang.org/x/oauth2"
)

// OIDCProviderConfig is an alias for config.OIDCConfig.
// Kept as a type alias for backward compatibility with existing code
// that references auth.OIDCProviderConfig.
type OIDCProviderConfig = config.OIDCConfig

// ErrOIDCNonceMismatch is the canonical error message returned when an ID
// token's `nonce` claim does not match the value the client committed at
// auth-request time. Shared between the web callback and mobile-exchange
// paths so the audit classifier and error mapper can match by exact string
// (cheaper and less brittle than substring matching). Exported so the
// server package can reference the same literal when categorizing errors.
const ErrOIDCNonceMismatch = "oidc id token nonce mismatch"

// OIDCProvider wraps the go-oidc provider and oauth2 config for a single OIDC identity provider.
type OIDCProvider struct {
	Config       OIDCProviderConfig
	provider     *oidc.Provider
	oauth2Config oauth2.Config
	verifier     *oidc.IDTokenVerifier
	httpClient   *http.Client // custom TLS client for token exchange
	stateStore   *OIDCStateStore
	logger       *slog.Logger
}

// oidcClaims captures common OIDC claims for user mapping.
type oidcClaims struct {
	Email             string `json:"email"`
	EmailVerified     bool   `json:"email_verified"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
	Subject           string `json:"sub"`
	// Groups is extracted separately because it can be string or []string.
}

// NewOIDCProvider creates an OIDC provider by performing discovery against the issuer URL.
func NewOIDCProvider(ctx context.Context, config OIDCProviderConfig, stateStore *OIDCStateStore, logger *slog.Logger) (*OIDCProvider, error) {
	if config.IssuerURL == "" {
		return nil, fmt.Errorf("OIDC provider %q: issuerURL is required", config.ID)
	}
	if config.ClientID == "" {
		return nil, fmt.Errorf("OIDC provider %q: clientID is required", config.ID)
	}
	if config.RedirectURL == "" {
		return nil, fmt.Errorf("OIDC provider %q: redirectURL is required", config.ID)
	}

	// Apply defaults
	if config.UsernameClaim == "" {
		config.UsernameClaim = "email"
	}
	if config.GroupsClaim == "" {
		config.GroupsClaim = "groups"
	}
	if len(config.Scopes) == 0 {
		config.Scopes = []string{oidc.ScopeOpenID, "email", "profile"}
	}

	// Build HTTP client with optional custom TLS
	httpClient, err := buildOIDCHTTPClient(config)
	if err != nil {
		return nil, fmt.Errorf("OIDC provider %q: building HTTP client: %w", config.ID, err)
	}

	// Use custom HTTP client for OIDC discovery
	discoveryCtx := oidc.ClientContext(ctx, httpClient)
	provider, err := oidc.NewProvider(discoveryCtx, config.IssuerURL)
	if err != nil {
		return nil, fmt.Errorf("OIDC provider %q: discovery failed: %w", config.ID, err)
	}

	verifier := provider.Verifier(&oidc.Config{
		ClientID:             config.ClientID,
		SupportedSigningAlgs: []string{"RS256", "ES256"},
	})

	oauth2Config := oauth2.Config{
		ClientID:     config.ClientID,
		ClientSecret: config.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  config.RedirectURL,
		Scopes:       config.Scopes,
	}

	return &OIDCProvider{
		Config:       config,
		provider:     provider,
		oauth2Config: oauth2Config,
		verifier:     verifier,
		httpClient:   httpClient,
		stateStore:   stateStore,
		logger:       logger.With("oidc_provider", config.ID),
	}, nil
}

// Step-up callback failures (passkey plan KTD9). The server maps each to an
// audit detail; none of them opens a window.
var (
	// ErrOIDCFlowKind: a flow reached the callback branch for another kind
	// (a sign-in state on the step-up branch, or the reverse).
	ErrOIDCFlowKind = errors.New("oidc flow is not of the expected kind")
	// ErrStepUpBinderMismatch: the browser finishing the flow is not the one
	// that started it.
	ErrStepUpBinderMismatch = errors.New("step-up binder does not match")
	// ErrStepUpSubjectMismatch: the IdP signed in a different account.
	ErrStepUpSubjectMismatch = errors.New("step-up signed in a different account")
	// ErrStepUpAuthTimeMissing: the ID token carries no auth_time, so a fresh
	// sign-in cannot be proven.
	ErrStepUpAuthTimeMissing = errors.New("step-up id token has no auth_time")
	// ErrStepUpAuthTimeStale: the IdP reused a sign-in from before the flow
	// started instead of asking again.
	ErrStepUpAuthTimeStale = errors.New("step-up sign-in predates the request")
)

// randomHex returns n random bytes, hex-encoded.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// hashStepUpBinder is the form a step-up binder is stored in.
func hashStepUpBinder(binder string) string {
	sum := sha256.Sum256([]byte(binder))
	return hex.EncodeToString(sum[:])
}

// oidcUserID is the [User.ID] of an OIDC user.
func oidcUserID(providerID, subject string) string {
	return fmt.Sprintf("oidc:%s:%s", providerID, subject)
}

// newFlow stores a flow with fresh state, nonce and PKCE verifier and
// returns its authorization URL. fill sets kind-specific fields before the
// flow is stored; opts add authorization parameters.
func (p *OIDCProvider) newFlow(fill func(*OIDCFlowState), opts ...oauth2.AuthCodeOption) (string, error) {
	// State parameter (CSRF protection)
	state, err := randomHex(16)
	if err != nil {
		return "", fmt.Errorf("generating state: %w", err)
	}
	// Nonce (ID token anti-replay)
	nonce, err := randomHex(16)
	if err != nil {
		return "", fmt.Errorf("generating nonce: %w", err)
	}
	verifier := oauth2.GenerateVerifier()

	flow := OIDCFlowState{
		State:        state,
		Nonce:        nonce,
		PKCEVerifier: verifier,
		ProviderID:   p.Config.ID,
		CreatedAt:    time.Now(),
	}
	if fill != nil {
		fill(&flow)
	}
	if err := p.stateStore.Store(flow); err != nil {
		return "", err
	}

	opts = append([]oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)}, opts...)
	return p.oauth2Config.AuthCodeURL(state, opts...), nil
}

// LoginRedirect generates OIDC authorization URL with state, nonce, and PKCE.
// The caller should redirect the user's browser to the returned URL.
func (p *OIDCProvider) LoginRedirect() (redirectURL string, err error) {
	return p.newFlow(nil)
}

// StepUpRedirect starts a step-up flow (KTD9) for sign-in session sessionID
// of user subject, who must belong to this provider. The authorization URL
// asks the IdP for a fresh sign-in (prompt=login, max_age=0); the callback
// still checks auth_time, since both are only requests. binder must be set
// as a cookie on the starting browser and presented at the callback; only
// its hash is stored. An empty returnPath marks a popup flow.
func (p *OIDCProvider) StepUpRedirect(sessionID, subject, returnPath string) (redirectURL, binder string, err error) {
	if sessionID == "" {
		return "", "", errors.New("step-up needs a session id")
	}
	prefix := oidcUserID(p.Config.ID, "")
	if !strings.HasPrefix(subject, prefix) || len(subject) == len(prefix) {
		return "", "", errors.New("step-up subject does not belong to this provider")
	}
	binder, err = randomHex(32)
	if err != nil {
		return "", "", fmt.Errorf("generating binder: %w", err)
	}
	redirectURL, err = p.newFlow(func(f *OIDCFlowState) {
		f.Kind = OIDCFlowStepUp
		f.SessionID = sessionID
		f.Subject = subject
		f.ReturnPath = returnPath
		f.BinderHash = hashStepUpBinder(binder)
	}, oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	if err != nil {
		return "", "", err
	}
	return redirectURL, binder, nil
}

// exchangeAndVerify trades the code for tokens and returns the verified ID
// token, whose nonce must match the flow's.
func (p *OIDCProvider) exchangeAndVerify(ctx context.Context, code string, flowState *OIDCFlowState) (*oidc.IDToken, error) {
	// Inject the custom HTTP client (with TLS config) into the context for token exchange.
	// Without this, Exchange falls back to http.DefaultClient, ignoring CACertPath/TLSInsecure.
	exchangeCtx := oidc.ClientContext(ctx, p.httpClient)

	// Exchange code for tokens with PKCE verifier
	oauth2Token, err := p.oauth2Config.Exchange(exchangeCtx, code, oauth2.VerifierOption(flowState.PKCEVerifier))
	if err != nil {
		return nil, fmt.Errorf("token exchange failed: %w", err)
	}

	// Extract ID token from OAuth2 token response
	rawIDToken, ok := oauth2Token.Extra("id_token").(string)
	if !ok {
		return nil, fmt.Errorf("no id_token in token response")
	}

	// Verify ID token (signature, issuer, audience, expiry)
	idToken, err := p.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return nil, fmt.Errorf("ID token verification failed: %w", err)
	}

	// Validate nonce (go-oidc does NOT validate this automatically)
	if idToken.Nonce != flowState.Nonce {
		return nil, fmt.Errorf("%s", ErrOIDCNonceMismatch)
	}
	return idToken, nil
}

// HandleStepUpCallback finishes a step-up flow (KTD9). It succeeds only when
// the browser presents the flow's binder, the IdP signed in the flow's own
// subject, and the ID token's auth_time shows a sign-in at or after the flow
// started. It returns the re-verified user and never mints a session.
func (p *OIDCProvider) HandleStepUpCallback(ctx context.Context, code string, flowState *OIDCFlowState, binder string) (*User, error) {
	if flowState.Kind != OIDCFlowStepUp {
		return nil, ErrOIDCFlowKind
	}
	if flowState.ProviderID != p.Config.ID {
		return nil, errors.New("step-up flow belongs to another provider")
	}
	if binder == "" || flowState.BinderHash == "" ||
		subtle.ConstantTimeCompare([]byte(hashStepUpBinder(binder)), []byte(flowState.BinderHash)) != 1 {
		return nil, ErrStepUpBinderMismatch
	}

	idToken, err := p.exchangeAndVerify(ctx, code, flowState)
	if err != nil {
		return nil, err
	}
	if oidcUserID(p.Config.ID, idToken.Subject) != flowState.Subject {
		return nil, ErrStepUpSubjectMismatch
	}

	var claims struct {
		oidcClaims
		AuthTime *float64 `json:"auth_time"`
	}
	if err := idToken.Claims(&claims); err != nil {
		return nil, fmt.Errorf("extracting claims: %w", err)
	}
	if claims.AuthTime == nil {
		return nil, ErrStepUpAuthTimeMissing
	}
	// auth_time has whole-second precision, so compare against the start
	// truncated to the second.
	if time.Unix(int64(*claims.AuthTime), 0).Before(flowState.CreatedAt.Truncate(time.Second)) {
		return nil, ErrStepUpAuthTimeStale
	}

	user := p.mapClaimsToUser(&claims.oidcClaims, p.extractGroups(idToken), idToken.Subject)
	if user == nil {
		return nil, fmt.Errorf("failed to map OIDC claims to user")
	}
	return user, nil
}

// HandleCallback exchanges the authorization code for tokens, verifies the ID token,
// and maps claims to a k8sCenter User.
func (p *OIDCProvider) HandleCallback(ctx context.Context, code string, flowState *OIDCFlowState) (*User, error) {
	// A step-up state must never sign anyone in.
	if flowState.Kind != OIDCFlowLogin {
		return nil, ErrOIDCFlowKind
	}
	idToken, err := p.exchangeAndVerify(ctx, code, flowState)
	if err != nil {
		return nil, err
	}

	// Extract claims
	var claims oidcClaims
	if err := idToken.Claims(&claims); err != nil {
		return nil, fmt.Errorf("extracting claims: %w", err)
	}

	// Reject unverified emails when using email as the username claim (identity spoofing prevention)
	if p.Config.UsernameClaim == "email" && claims.Email != "" && !claims.EmailVerified {
		return nil, fmt.Errorf("email address not verified by identity provider")
	}

	// Extract groups claim (can be string or []string depending on provider)
	groups := p.extractGroups(idToken)

	// Map claims to k8sCenter user
	user := p.mapClaimsToUser(&claims, groups, idToken.Subject)
	if user == nil {
		return nil, fmt.Errorf("failed to map OIDC claims to user")
	}

	// Validate email domain if configured
	if len(p.Config.AllowedDomains) > 0 {
		if !p.isAllowedDomain(claims.Email) {
			return nil, fmt.Errorf("email domain not allowed")
		}
	}

	return user, nil
}

// extractGroups reads the groups claim from the ID token.
// Handles both string and []string formats (provider inconsistency per k8s issue #33290).
func (p *OIDCProvider) extractGroups(idToken *oidc.IDToken) []string {
	// Extract raw claims map to handle dynamic types
	var rawClaims map[string]any
	if err := idToken.Claims(&rawClaims); err != nil {
		p.logger.Warn("failed to extract raw claims for groups", "error", err)
		return nil
	}

	groupsRaw, ok := rawClaims[p.Config.GroupsClaim]
	if !ok {
		return nil
	}

	switch v := groupsRaw.(type) {
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	case []any:
		groups := make([]string, 0, len(v))
		for _, g := range v {
			if s, ok := g.(string); ok && s != "" {
				groups = append(groups, s)
			}
		}
		return groups
	default:
		p.logger.Warn("unexpected groups claim type", "type", fmt.Sprintf("%T", groupsRaw))
		return nil
	}
}

// mapClaimsToUser builds a k8sCenter User from OIDC claims.
func (p *OIDCProvider) mapClaimsToUser(claims *oidcClaims, groups []string, subject string) *User {
	// Determine Kubernetes username from configured claim
	var k8sUsername string
	switch p.Config.UsernameClaim {
	case "email":
		k8sUsername = claims.Email
	case "preferred_username":
		k8sUsername = claims.PreferredUsername
	case "name":
		k8sUsername = claims.Name
	case "sub":
		k8sUsername = subject
	default:
		k8sUsername = claims.Email // fallback
	}

	if k8sUsername == "" {
		// Fallback chain: email → preferred_username → subject
		k8sUsername = claims.Email
		if k8sUsername == "" {
			k8sUsername = claims.PreferredUsername
		}
		if k8sUsername == "" {
			k8sUsername = subject
		}
	}

	// Apply groups prefix
	k8sGroups := make([]string, 0, len(groups)+1)
	k8sGroups = append(k8sGroups, "k8scenter:users") // all authenticated users
	for _, g := range groups {
		k8sGroups = append(k8sGroups, p.Config.GroupsPrefix+g)
	}

	// Determine display username
	displayName := claims.PreferredUsername
	if displayName == "" {
		displayName = claims.Email
	}
	if displayName == "" {
		displayName = subject
	}

	return &User{
		ID:                 oidcUserID(p.Config.ID, subject),
		shadow:             oidcIdentity(p.Config.ID, p.Config.IssuerURL, subject, groups),
		Username:           displayName,
		Provider:           "oidc",
		KubernetesUsername: k8sUsername,
		KubernetesGroups:   k8sGroups,
		Roles:              []string{"user"}, // OIDC users get "user" role by default
	}
}

// isAllowedDomain checks if the email domain is in the allowed list.
func (p *OIDCProvider) isAllowedDomain(email string) bool {
	if len(p.Config.AllowedDomains) == 0 {
		return true
	}
	parts := strings.SplitN(email, "@", 2)
	if len(parts) != 2 {
		return false
	}
	domain := strings.ToLower(parts[1])
	for _, allowed := range p.Config.AllowedDomains {
		if strings.ToLower(allowed) == domain {
			return true
		}
	}
	return false
}

// buildOIDCHTTPClient creates an HTTP client with optional custom TLS configuration.
func buildOIDCHTTPClient(config OIDCProviderConfig) (*http.Client, error) {
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	if config.TLSInsecure {
		tlsConfig.InsecureSkipVerify = true
	}

	if config.CACertPath != "" {
		caCert, err := os.ReadFile(config.CACertPath)
		if err != nil {
			return nil, fmt.Errorf("reading CA cert: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA cert from %s", config.CACertPath)
		}
		tlsConfig.RootCAs = pool
	}

	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: tlsConfig,
		},
	}, nil
}
