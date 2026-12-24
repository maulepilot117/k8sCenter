package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/kubecenter/kubecenter/internal/config"
)

// ErrLDAPTransient wraps connection / timeout / unexpected server failures
// during LDAP revalidation. Callers can branch on it to apply a bounded
// grace window (reuse last-known identity) rather than logging every LDAP
// user out the moment the directory has a brief hiccup. Definitive
// rejections — user not found, account disabled, bad service-account
// credentials — are NOT wrapped in this sentinel; they return
// [ErrInvalidCredentials] and the caller must fail closed.
var ErrLDAPTransient = errors.New("ldap transient failure")

const (
	ldapDialTimeout      = 5 * time.Second
	ldapOperationTimeout = 10 * time.Second
)

// usernameAllowlist restricts LDAP usernames to safe characters as a defense-in-depth
// measure against LDAP injection (in addition to ldap.EscapeFilter).
var usernameAllowlist = regexp.MustCompile(`^[a-zA-Z0-9._@-]+$`)

// isPlaintextLDAPURL reports whether the given LDAP URL uses the
// cleartext `ldap://` scheme. Comparison is case-insensitive because
// go-ldap's DialURL lowercases the scheme before dispatching, so
// `LDAP://` and `Ldap://` both dial plaintext TCP. A case-sensitive
// strings.HasPrefix check would silently miss those forms. Audit
// finding P3-1 + Phase 7 ce-code-review C-1.
func isPlaintextLDAPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.ToLower(u.Scheme) == "ldap"
}

// LDAPProvider authenticates users against an LDAP directory using bind+search.
type LDAPProvider struct {
	config LDAPProviderConfig
	logger *slog.Logger
}

// LDAPProviderConfig is an alias for config.LDAPConfig.
// Kept as a type alias for backward compatibility with existing code
// that references auth.LDAPProviderConfig.
type LDAPProviderConfig = config.LDAPConfig

// NewLDAPProvider creates a new LDAP provider with the given configuration.
func NewLDAPProvider(config LDAPProviderConfig, logger *slog.Logger) *LDAPProvider {
	if config.GroupNameAttr == "" {
		config.GroupNameAttr = "cn"
	}
	if config.UsernameMapAttr == "" {
		config.UsernameMapAttr = "uid"
	}
	if len(config.UserAttributes) == 0 {
		config.UserAttributes = []string{"dn", "uid", "mail", "cn", "sAMAccountName", "memberOf"}
	}
	p := &LDAPProvider{
		config: config,
		logger: logger.With("ldap_provider", config.ID),
	}
	// P3-1 (2026-05-22 audit): when the operator explicitly opted in
	// via auth.ldap[].insecureplaintext, the config validator already
	// allowed boot but the runtime should remind on every restart that
	// service-account + user-bind credentials are leaving the host in
	// the clear. Without the opt-in, config.validate() would have
	// returned an error before reaching this constructor.
	if isPlaintextLDAPURL(config.URL) && !config.StartTLS {
		p.logger.Warn("LDAP connection is plaintext — credentials will be transmitted unencrypted. Operator opted in via insecureplaintext=true; switch to ldaps:// or enable StartTLS for production.")
	}
	return p
}

func (p *LDAPProvider) Type() string { return "ldap" }

// Authenticate performs LDAP bind+search authentication.
// 1. Validates username against allowlist
// 2. Connects to LDAP server
// 3. Binds as service account
// 4. Searches for user DN
// 5. Binds as user to verify password
// 6. Fetches group membership
// 7. Maps attributes to auth.User
func (p *LDAPProvider) Authenticate(ctx context.Context, creds Credentials) (*User, error) {
	// Defense-in-depth: validate username before any LDAP interaction
	if !usernameAllowlist.MatchString(creds.Username) {
		return nil, ErrInvalidCredentials
	}

	conn, err := p.connect()
	if err != nil {
		p.logger.Error("LDAP connection failed", "error", err)
		return nil, ErrInvalidCredentials
	}
	defer conn.Close()

	// Step 1: Bind as service account
	if err := conn.Bind(p.config.BindDN, p.config.BindPassword); err != nil {
		p.logger.Error("LDAP service account bind failed", "error", err)
		return nil, ErrInvalidCredentials
	}

	// Step 2: Search for the user
	escapedUsername := ldap.EscapeFilter(creds.Username)
	filter := strings.ReplaceAll(p.config.UserFilter, "{0}", escapedUsername)

	searchReq := ldap.NewSearchRequest(
		p.config.UserBaseDN,
		ldap.ScopeWholeSubtree,
		ldap.NeverDerefAliases,
		2, // SizeLimit: expect exactly 1 result, 2 to detect ambiguity
		int(ldapOperationTimeout.Seconds()),
		false,
		filter,
		p.config.UserAttributes,
		nil,
	)

	result, err := conn.Search(searchReq)
	if err != nil {
		p.logger.Error("LDAP user search failed", "error", err)
		return nil, ErrInvalidCredentials
	}

	if len(result.Entries) == 0 {
		return nil, ErrInvalidCredentials
	}
	if len(result.Entries) > 1 {
		p.logger.Warn("LDAP search returned multiple entries", "username", creds.Username, "count", len(result.Entries))
		return nil, ErrInvalidCredentials
	}

	userEntry := result.Entries[0]
	userDN := userEntry.DN

	// Step 3: Bind as the user to verify their password
	if err := conn.Bind(userDN, creds.Password); err != nil {
		if ldap.IsErrorWithCode(err, ldap.LDAPResultInvalidCredentials) {
			return nil, ErrInvalidCredentials
		}
		p.logger.Error("LDAP user bind failed", "error", err)
		return nil, ErrInvalidCredentials
	}

	// Step 4: Rebind as service account to fetch groups
	if err := conn.Bind(p.config.BindDN, p.config.BindPassword); err != nil {
		p.logger.Error("LDAP service account rebind failed", "error", err)
		return nil, ErrInvalidCredentials
	}

	// Step 5: Get group membership
	groups := p.getGroups(conn, userEntry, userDN)

	// Step 6: Map to auth.User
	return p.mapToUser(userEntry, groups), nil
}

// TestConnection verifies LDAP connectivity and service account bind.
func (p *LDAPProvider) TestConnection(_ context.Context) error {
	conn, err := p.connect()
	if err != nil {
		return fmt.Errorf("connection failed: %w", err)
	}
	defer conn.Close()

	if err := conn.Bind(p.config.BindDN, p.config.BindPassword); err != nil {
		return fmt.Errorf("service account bind failed: %w", err)
	}

	return nil
}

// connect establishes a connection to the LDAP server with optional TLS.
func (p *LDAPProvider) connect() (*ldap.Conn, error) {
	tlsConfig, err := p.buildTLSConfig()
	if err != nil {
		return nil, err
	}

	conn, err := ldap.DialURL(p.config.URL,
		ldap.DialWithTLSConfig(tlsConfig),
		ldap.DialWithDialer(&net.Dialer{Timeout: ldapDialTimeout}),
	)
	if err != nil {
		return nil, fmt.Errorf("LDAP dial failed: %w", err)
	}

	conn.SetTimeout(ldapOperationTimeout)

	// Upgrade to TLS if using StartTLS on a plaintext connection.
	// Case-insensitive scheme check matches go-ldap's DialURL
	// behaviour (see isPlaintextLDAPURL).
	if p.config.StartTLS && isPlaintextLDAPURL(p.config.URL) {
		if err := conn.StartTLS(tlsConfig); err != nil {
			conn.Close()
			return nil, fmt.Errorf("StartTLS failed: %w", err)
		}
	}

	return conn, nil
}

// buildTLSConfig creates a TLS configuration for the LDAP connection.
func (p *LDAPProvider) buildTLSConfig() (*tls.Config, error) {
	tlsConfig := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: p.config.TLSInsecure,
	}

	if p.config.CACertPath != "" {
		caCert, err := os.ReadFile(p.config.CACertPath)
		if err != nil {
			return nil, fmt.Errorf("reading CA cert: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("failed to parse CA cert from %s", p.config.CACertPath)
		}
		tlsConfig.RootCAs = pool
	}

	return tlsConfig, nil
}

// getGroups retrieves group membership for a user.
// First tries memberOf attribute on the user entry, then falls back to group search.
func (p *LDAPProvider) getGroups(conn *ldap.Conn, userEntry *ldap.Entry, userDN string) []string {
	groups, _ := p.checkedGroups(conn.Search, userEntry, userDN, false)
	return groups
}

// A partial directory response can omit a deny group. Investigation
// requests must pause instead of interpreting such a response as no groups.
func (p *LDAPProvider) checkedGroups(search func(*ldap.SearchRequest) (*ldap.SearchResult, error), userEntry *ldap.Entry, userDN string, strict bool) ([]string, error) {
	memberOf := userEntry.GetAttributeValues("memberOf")
	if strict {
		memberOf = nil
		for _, a := range userEntry.Attributes {
			if strings.EqualFold(a.Name, "memberOf") {
				memberOf = append(memberOf, a.Values...)
			}
			if strings.HasPrefix(strings.ToLower(a.Name), "memberof;") {
				return nil, ErrLDAPTransient
			}
		}
	}
	// Try memberOf attribute first (common in Active Directory)
	if len(memberOf) > 0 {
		groups := make([]string, 0, len(memberOf))
		for _, groupDN := range memberOf {
			// Extract CN from the group DN
			cn := extractCNFromDN(groupDN)
			if strict {
				dn, err := ldap.ParseDN(groupDN)
				if err != nil || len(dn.RDNs) == 0 || len(dn.RDNs[0].Attributes) != 1 || !strings.EqualFold(dn.RDNs[0].Attributes[0].Type, "cn") {
					return nil, ErrLDAPTransient
				}
				cn = dn.RDNs[0].Attributes[0].Value
			}
			if cn != "" {
				groups = append(groups, cn)
			}
		}
		if strict && len(groups) != len(memberOf) {
			return nil, ErrLDAPTransient
		}
		if len(groups) > 0 {
			return groups, nil
		}
	}

	// Fall back to group search if configured
	if p.config.GroupBaseDN == "" || p.config.GroupFilter == "" {
		return nil, nil
	}

	filter := strings.ReplaceAll(p.config.GroupFilter, "{0}", ldap.EscapeFilter(userDN))
	searchReq := ldap.NewSearchRequest(
		p.config.GroupBaseDN,
		ldap.ScopeWholeSubtree,
		ldap.NeverDerefAliases,
		100, // SizeLimit
		int(ldapOperationTimeout.Seconds()),
		false,
		filter,
		[]string{p.config.GroupNameAttr},
		nil,
	)

	result, err := search(searchReq)
	if err != nil {
		if strict {
			return nil, ErrLDAPTransient
		}
		p.logger.Warn("LDAP group search failed", "error", err)
		return nil, nil
	}
	if strict && len(result.Referrals) > 0 {
		return nil, ErrLDAPTransient
	}

	groups := make([]string, 0, len(result.Entries))
	for _, entry := range result.Entries {
		name := entry.GetAttributeValue(p.config.GroupNameAttr)
		if strict {
			values := entry.GetEqualFoldAttributeValues(p.config.GroupNameAttr)
			if len(values) != 1 {
				return nil, ErrLDAPTransient
			}
			name = values[0]
		}
		if strict && name == "" {
			return nil, ErrLDAPTransient
		}
		if name != "" {
			groups = append(groups, name)
		}
	}
	return groups, nil
}

// mapToUser converts an LDAP entry and groups to an auth.User.
func (p *LDAPProvider) mapToUser(entry *ldap.Entry, groups []string) *User {
	// Determine Kubernetes username
	k8sUsername := entry.GetAttributeValue(p.config.UsernameMapAttr)
	if k8sUsername == "" {
		// Fallback chain: uid → sAMAccountName → mail → DN
		for _, attr := range []string{"uid", "sAMAccountName", "mail"} {
			k8sUsername = entry.GetAttributeValue(attr)
			if k8sUsername != "" {
				break
			}
		}
		if k8sUsername == "" {
			k8sUsername = entry.DN
		}
	}

	// Apply groups prefix
	k8sGroups := make([]string, 0, len(groups)+1)
	k8sGroups = append(k8sGroups, "k8scenter:users")
	for _, g := range groups {
		k8sGroups = append(k8sGroups, p.config.GroupsPrefix+g)
	}

	// Display name
	displayName := entry.GetAttributeValue("cn")
	if displayName == "" {
		displayName = k8sUsername
	}

	return &User{
		ID:                 fmt.Sprintf("ldap:%s:%s", p.config.ID, entry.DN),
		Username:           displayName,
		Provider:           "ldap",
		KubernetesUsername: k8sUsername,
		KubernetesGroups:   k8sGroups,
		Roles:              []string{"user"},
	}
}

// Revalidate re-authorizes a previously authenticated LDAP user without
// re-prompting for their password. It binds as the service account,
// searches for the user by DN, and returns a freshly mapped [*User] with
// the directory's current group membership. The refresh handler calls
// this on every refresh so that revoked identity (account disabled,
// group removed) propagates within the LDAP refresh-token cap rather
// than waiting for the cached session to expire — closes audit finding
// P2-3 (2026-05-22).
//
// Error contract:
//   - Returns [ErrInvalidCredentials] when the user is no longer present
//     (search returned zero entries), the DN is malformed, or the entry
//     set is ambiguous. The caller MUST fail closed on these — the user
//     is genuinely gone from the directory.
//   - Returns an error wrapping [ErrLDAPTransient] for connection,
//     timeout, and unexpected-server errors. The caller MAY fall back to
//     last-known identity within a bounded grace window to avoid
//     evicting every active LDAP user during a brief directory outage.
//
// Inputs:
//   - ctx: only checked once, after connect() and before Bind. The
//     underlying ldap.Conn operations are bounded by
//     [ldapOperationTimeout] (10s wall-clock deadline set via SetTimeout)
//     but do NOT propagate ctx cancellation mid-call — a context canceled
//     while Bind / Search is in flight is observed only after the LDAP
//     op returns or the 10s deadline expires. Filed as a Phase 3
//     follow-up; the current bound is acceptable for refresh latency.
//   - userDN: the user's distinguished name as captured at login time
//     (the second-colon-separated segment of the session UserID).
func (p *LDAPProvider) Revalidate(ctx context.Context, userDN string) (*User, error) {
	return p.revalidate(ctx, userDN, "")
}

// RevalidateMembership requires a session-bound mapped name and a complete
// group lookup for AI export.
func (p *LDAPProvider) RevalidateMembership(ctx context.Context, userDN, mappedName string) (*User, error) {
	if mappedName == "" {
		return nil, ErrInvalidCredentials
	}
	return p.revalidate(ctx, userDN, mappedName)
}

func (p *LDAPProvider) revalidate(ctx context.Context, userDN, mappedName string) (*User, error) {
	if userDN == "" {
		return nil, ErrInvalidCredentials
	}

	conn, err := p.connect()
	if err != nil {
		return nil, fmt.Errorf("%w: connect: %w", ErrLDAPTransient, err)
	}
	defer conn.Close()

	// honor caller cancellation if it's already expired before any IO.
	if cerr := ctx.Err(); cerr != nil {
		return nil, fmt.Errorf("%w: %w", ErrLDAPTransient, cerr)
	}

	if berr := conn.Bind(p.config.BindDN, p.config.BindPassword); berr != nil {
		// Service-account credentials breaking is a configuration problem,
		// not a per-user signal. Classify as transient so an in-flight
		// admin rotation doesn't take down every LDAP session at once;
		// the operator still sees the failure in logs and the audit table.
		return nil, fmt.Errorf("%w: service bind: %w", ErrLDAPTransient, berr)
	}
	return p.lookupUser(conn.Search, userDN, mappedName)
}

// VerifyPassword re-checks the password of a user already signed in, for
// step-up re-verification. It binds as the user's DN (the one captured at
// sign-in and carried in the user id) rather than searching by login name,
// because the signed-in identity carries the entry's display name, not the
// value the UserFilter matches. It then reads the entry back so the caller
// can confirm it is the same identity.
//
// Error contract, as for [LDAPProvider.Revalidate]: a wrong password, a
// missing or malformed entry, and an ambiguous entry return
// [ErrInvalidCredentials]; connection, timeout, service-account and other
// server failures return an error wrapping [ErrLDAPTransient], so the
// caller can say the directory is unavailable instead of blaming the
// password.
func (p *LDAPProvider) VerifyPassword(ctx context.Context, userDN, password string) (*User, error) {
	// An empty password would make the bind an unauthenticated (anonymous)
	// bind, which many directories accept.
	if userDN == "" || password == "" {
		return nil, ErrInvalidCredentials
	}

	conn, err := p.connect()
	if err != nil {
		return nil, fmt.Errorf("%w: connect: %w", ErrLDAPTransient, err)
	}
	defer conn.Close()

	if cerr := ctx.Err(); cerr != nil {
		return nil, fmt.Errorf("%w: %w", ErrLDAPTransient, cerr)
	}

	if berr := conn.Bind(userDN, password); berr != nil {
		return nil, classifyUserBindError(berr)
	}
	if berr := conn.Bind(p.config.BindDN, p.config.BindPassword); berr != nil {
		return nil, fmt.Errorf("%w: service bind: %w", ErrLDAPTransient, berr)
	}
	return p.lookupUser(conn.Search, userDN, "")
}

// classifyUserBindError maps a failed bind as the user. A wrong password
// and a DN the directory does not know (or cannot parse) are definitive;
// anything else is a directory problem.
func classifyUserBindError(err error) error {
	for _, code := range []uint16{
		ldap.LDAPResultInvalidCredentials,
		ldap.LDAPResultNoSuchObject,
		ldap.LDAPResultInvalidDNSyntax,
	} {
		if ldap.IsErrorWithCode(err, code) {
			return ErrInvalidCredentials
		}
	}
	return fmt.Errorf("%w: user bind: %w", ErrLDAPTransient, err)
}

// lookupUser runs as the service account. AI rechecks login eligibility
// using the session's mapped name. Only the original DN may match.
func (p *LDAPProvider) lookupUser(search func(*ldap.SearchRequest) (*ldap.SearchResult, error), userDN, mappedName string) (*User, error) {
	strict := mappedName != ""
	base, scope, filter := userDN, ldap.ScopeBaseObject, "(objectClass=*)"
	if strict {
		base, scope = p.config.UserBaseDN, ldap.ScopeWholeSubtree
		filter = strings.ReplaceAll(p.config.UserFilter, "{0}", ldap.EscapeFilter(mappedName))
	}
	searchReq := ldap.NewSearchRequest(
		base,
		scope,
		ldap.NeverDerefAliases,
		2, // SizeLimit: expect exactly 1 entry; 2 surfaces ambiguity.
		int(ldapOperationTimeout.Seconds()),
		false,
		filter,
		p.config.UserAttributes,
		nil,
	)

	result, err := search(searchReq)
	if err != nil {
		if strict && ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded) {
			return nil, ErrInvalidCredentials
		}
		return nil, classifyLDAPError(err)
	}
	if strict && len(result.Referrals) != 0 {
		return nil, ErrLDAPTransient
	}

	switch len(result.Entries) {
	case 0:
		// Entry no longer exists — definitive rejection.
		return nil, ErrInvalidCredentials
	case 1:
		// happy path; fall through.
	default:
		// Ambiguous identity — refuse to choose. Logged for the operator.
		p.logger.Warn("LDAP entry lookup found multiple entries", "dn", userDN, "count", len(result.Entries))
		return nil, ErrInvalidCredentials
	}

	entry := result.Entries[0]
	if strict && entry.DN != userDN {
		return nil, ErrInvalidCredentials
	}
	groups, err := p.checkedGroups(search, entry, userDN, strict)
	if err != nil {
		return nil, err
	}
	return p.mapToUser(entry, groups), nil
}

// classifyLDAPError translates a go-ldap error into the public sentinel
// the refresh handler branches on. NoSuchObject is the only LDAP result
// code that means "user is gone from the directory"; everything else is
// a connectivity or server-side hiccup that the caller should treat as
// transient. This helper is unit-tested in isolation because the rest of
// the LDAP code path requires a live directory.
func classifyLDAPError(err error) error {
	if err == nil {
		return nil
	}
	if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
		return ErrInvalidCredentials
	}
	return fmt.Errorf("%w: %w", ErrLDAPTransient, err)
}

// extractCNFromDN extracts the CN value from a Distinguished Name.
// e.g., "CN=Developers,OU=Groups,DC=corp,DC=com" → "Developers"
func extractCNFromDN(dn string) string {
	parts := strings.SplitN(dn, ",", 2)
	if len(parts) == 0 {
		return ""
	}
	first := parts[0]
	if strings.HasPrefix(strings.ToUpper(first), "CN=") {
		return first[3:]
	}
	return ""
}
