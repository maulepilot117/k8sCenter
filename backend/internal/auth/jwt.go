package auth

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// AccessTokenLifetime is the duration an access token is valid.
	AccessTokenLifetime = 15 * time.Minute
	// RefreshTokenLifetime is the duration a refresh token is valid for
	// local + LDAP providers.
	RefreshTokenLifetime = 7 * 24 * time.Hour
	// OIDCRefreshTokenLifetime caps refresh tokens issued for OIDC-sourced
	// sessions. The shorter window means IdP-side revocation (account
	// disabled, group removed) takes effect within the hour rather than
	// waiting for the full 7-day rotation cycle.
	//
	// The alternative — re-validating each refresh against the IdP's
	// revocation_endpoint — would require persisting the IdP refresh token,
	// add per-refresh IdP latency, and tie the platform's availability to
	// the IdP's. The 1h cap is a pragmatic middle ground: documented as the
	// session-lifetime guarantee for OIDC users.
	OIDCRefreshTokenLifetime = 1 * time.Hour
	// LDAPRefreshTokenLifetime caps refresh tokens issued for LDAP-sourced
	// sessions. Mirrors the OIDC cap for the same reason: bounds the window
	// where a revoked LDAP identity (disabled account, removed group
	// membership) keeps minting valid access tokens. Combined with the
	// per-refresh LDAPProvider.Revalidate call in the refresh handler, the
	// worst-case revoked-user access drops from ~7 days to one access-token
	// lifetime (15min). Closes audit finding P2-3 (2026-05-22).
	LDAPRefreshTokenLifetime = 1 * time.Hour
	// RefreshTokenBytes is the length of random refresh tokens.
	RefreshTokenBytes = 32
)

// RefreshLifetimeFor returns the refresh token TTL for a given auth
// provider. OIDC and LDAP sessions get a 1h cap to bound revocation
// propagation against external identity stores; local sessions get the
// standard 7-day window.
func RefreshLifetimeFor(provider string) time.Duration {
	switch provider {
	case "oidc":
		return OIDCRefreshTokenLifetime
	case "ldap":
		return LDAPRefreshTokenLifetime
	default:
		return RefreshTokenLifetime
	}
}

// TokenClaims are the JWT claims for access tokens.
type TokenClaims struct {
	jwt.RegisteredClaims
	Username           string   `json:"username"`
	Provider           string   `json:"provider"`
	KubernetesUsername string   `json:"kubernetesUsername"`
	KubernetesGroups   []string `json:"kubernetesGroups"`
	Roles              []string `json:"roles"`
	// SessionID is the sign-in session id (see [User.SessionID]). Omitted
	// when empty so tokens without a session keep their old shape.
	SessionID string `json:"sid,omitempty"`
	// SessionEpoch is the local account's session epoch when the token was
	// minted (passkey plan KTD6); TokenValidator refuses it once the
	// account's epoch moves past it. Omitted at 0, so tokens keep their old
	// shape until an account's first bump.
	SessionEpoch int64 `json:"ep,omitempty"`
	// Scope narrows the session (see [User.Scope]). Omitted for a full
	// session, so those tokens keep their old shape.
	Scope string `json:"scope,omitempty"`
}

// ScopeEnroll is an enroll-only session (passkey plan KTD14): a password
// user signed in under the require-passkeys policy, who may register a
// passkey and nothing else. TokenValidator.Validate refuses it.
const ScopeEnroll = "enroll"

// TokenManager handles JWT creation and validation.
type TokenManager struct {
	signingKey []byte
	issuer     string
}

// NewTokenManager creates a TokenManager with the given HMAC-SHA256 signing key.
func NewTokenManager(signingKey []byte) *TokenManager {
	return &TokenManager{
		signingKey: signingKey,
		issuer:     "kubecenter",
	}
}

// generateJTI creates a cryptographically random JWT ID (16 bytes, hex-encoded).
func generateJTI() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating jti: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// IssueAccessToken creates a signed JWT access token for the given user.
func (tm *TokenManager) IssueAccessToken(user *User) (string, error) {
	jti, err := generateJTI()
	if err != nil {
		return "", err
	}

	now := time.Now()
	claims := TokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        jti,
			Subject:   user.ID,
			Issuer:    tm.issuer,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(AccessTokenLifetime)),
		},
		Username:           user.Username,
		Provider:           user.Provider,
		KubernetesUsername: user.KubernetesUsername,
		KubernetesGroups:   user.KubernetesGroups,
		Roles:              user.Roles,
		SessionID:          user.SessionID,
		SessionEpoch:       user.SessionEpoch,
		Scope:              user.Scope,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(tm.signingKey)
	if err != nil {
		return "", fmt.Errorf("signing access token: %w", err)
	}
	return signed, nil
}

// ValidateAccessToken parses and validates a JWT access token, returning the claims.
func (tm *TokenManager) ValidateAccessToken(tokenString string) (*TokenClaims, error) {
	token, err := jwt.ParseWithClaims(tokenString, &TokenClaims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return tm.signingKey, nil
	})
	if err != nil {
		return nil, fmt.Errorf("parsing token: %w", err)
	}

	claims, ok := token.Claims.(*TokenClaims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("invalid token claims")
	}
	return claims, nil
}

// UserFromClaims reconstructs a User from validated JWT claims.
func UserFromClaims(claims *TokenClaims) *User {
	return &User{
		ID:                 claims.Subject,
		Username:           claims.Username,
		Provider:           claims.Provider,
		KubernetesUsername: claims.KubernetesUsername,
		KubernetesGroups:   claims.KubernetesGroups,
		Roles:              claims.Roles,
		SessionID:          claims.SessionID,
		SessionEpoch:       claims.SessionEpoch,
		Scope:              claims.Scope,
	}
}

// NewSessionID returns a random id for a new sign-in session (16 bytes,
// hex-encoded). See [User.SessionID].
func NewSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating session id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// GenerateRefreshToken creates a cryptographically random refresh token.
func GenerateRefreshToken() (string, error) {
	b := make([]byte, RefreshTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating refresh token: %w", err)
	}
	return hex.EncodeToString(b), nil
}
