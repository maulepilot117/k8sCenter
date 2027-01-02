package auth

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// User represents an authenticated user with Kubernetes identity mappings.
type User struct {
	// Verified provider identity is internal to a fresh sign-in. Never
	// recover these values from display aliases or a refreshed JWT.
	shadow             *providerIdentity
	ID                 string   `json:"id"`
	Username           string   `json:"username"`
	Provider           string   `json:"provider"` // "local", "oidc", "ldap"
	KubernetesUsername string   `json:"kubernetesUsername"`
	KubernetesGroups   []string `json:"kubernetesGroups"`
	Roles              []string `json:"roles"`
	// SessionID identifies the sign-in session (the refresh-token family)
	// this identity was authenticated under. It is stable across token
	// rotation, carried in the access token's "sid" claim, and keys
	// per-session state such as step-up grants. Empty for identities that
	// did not come from a token (store lookups, tests) and for tokens
	// minted before the claim existed. Never serialised.
	SessionID string `json:"-"`
	// SessionEpoch is the local account's session epoch this identity was
	// authenticated at, carried in the access token's "ep" claim (passkey
	// plan KTD6). Zero for other providers. Never serialised.
	SessionEpoch int64 `json:"-"`
	// Scope narrows what the session may do: empty is a full session,
	// ScopeEnroll an enroll-only one (passkey plan KTD14). Carried in the
	// access token's "scope" claim. Never serialised.
	Scope string `json:"-"`
}

// IsAdmin returns true if the user has the "admin" role.
func IsAdmin(u *User) bool {
	for _, r := range u.Roles {
		if r == "admin" {
			return true
		}
	}
	return false
}

// Credentials holds login credentials for authentication.
type Credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Provider string `json:"provider,omitempty"` // optional: "local" (default), "ldap", or LDAP provider ID
}

// AuthProvider is the interface for credential-based authentication backends (local, LDAP).
type AuthProvider interface {
	// Authenticate validates credentials and returns the authenticated user.
	Authenticate(ctx context.Context, credentials Credentials) (*User, error)
	// Type returns the provider type identifier (e.g., "local", "ldap").
	Type() string
}

// UserLookup is implemented by providers that can look up users by ID (for token refresh).
type UserLookup interface {
	GetUserByID(id string) (*User, error)
}

// ProviderInfo describes a configured auth provider for the login page.
type ProviderInfo struct {
	ID          string `json:"id"`
	Type        string `json:"type"` // "local", "oidc", "ldap"
	DisplayName string `json:"displayName"`
	LoginURL    string `json:"loginURL,omitempty"` // only for OIDC (redirect-based)
}

// Sentinel errors for the auth package. Use errors.Is() for comparison.
var (
	ErrInvalidCredentials = errors.New("invalid credentials")
	ErrUserNotFound       = errors.New("user not found")
	ErrDuplicateUser      = errors.New("user already exists")
	ErrSetupCompleted     = errors.New("setup already completed")
	ErrPasswordInvalid    = errors.New("password must be 8-128 characters")
	ErrLastAdmin          = errors.New("cannot delete the last admin user")
	ErrSelfDelete         = errors.New("cannot delete your own account")
)

// contextKey is an unexported type for context keys to prevent collisions.
type contextKey int

const userContextKey contextKey = 0

// UserFromContext extracts the authenticated user from the request context.
func UserFromContext(ctx context.Context) (*User, bool) {
	u, ok := ctx.Value(userContextKey).(*User)
	return u, ok
}

// ContextWithUser returns a new context carrying the authenticated user.
func ContextWithUser(ctx context.Context, user *User) context.Context {
	if user != nil && len(user.KubernetesGroups) > 1 {
		ctx = context.WithValue(ctx, groupMemoKey{}, &groupMemo{})
	}
	return context.WithValue(ctx, userContextKey, user)
}

type groupMemoKey struct{}
type groupMemo struct {
	once   sync.Once
	groups []string
	key    string
}

// GroupKey encodes a group multiset without delimiter ambiguity. Batch
// reviews share only the encoding, never an authorization decision. Check
// against a private snapshot since callers may request another identity.
func GroupKey(ctx context.Context, groups []string) string {
	if len(groups) == 0 {
		return ""
	}
	if len(groups) == 1 {
		return strconv.Itoa(len(groups[0])) + ":" + groups[0]
	}
	if m, ok := ctx.Value(groupMemoKey{}).(*groupMemo); ok {
		m.once.Do(func() {
			m.groups = slices.Clone(groups)
			m.key = sortedGroups(m.groups)
		})
		if slices.Equal(m.groups, groups) {
			return m.key
		}
	}
	return sortedGroups(groups)
}

func sortedGroups(groups []string) string {
	sorted := slices.Clone(groups)
	slices.Sort(sorted)
	var key strings.Builder
	for _, group := range sorted {
		key.WriteString(strconv.Itoa(len(group)))
		key.WriteByte(':')
		key.WriteString(group)
	}
	return key.String()
}
