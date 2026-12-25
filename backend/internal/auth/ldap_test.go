package auth

import (
	"errors"
	"fmt"
	"testing"

	"github.com/go-ldap/ldap/v3"
)

func TestLDAPInvestigationUserFilter(t *testing.T) {
	const dn = "cn=bob,ou=users,dc=org"
	const name = "bob*(ops)"
	p := NewLDAPProvider(LDAPProviderConfig{
		ID: "corp", UserBaseDN: "ou=users,dc=org", UserFilter: "(&(uid={0})(enabled=TRUE))",
	}, testLogger())
	entry := ldap.NewEntry(dn, map[string][]string{"uid": {name}})
	other := ldap.NewEntry("cn=other,ou=users,dc=org", map[string][]string{"uid": {name}})
	for _, tc := range []struct {
		label  string
		result ldap.SearchResult
		want   error
	}{
		{"eligible", ldap.SearchResult{Entries: []*ldap.Entry{entry}}, nil},
		{"excluded", ldap.SearchResult{}, ErrInvalidCredentials},
		{"wrong DN", ldap.SearchResult{Entries: []*ldap.Entry{other}}, ErrInvalidCredentials},
		{"ambiguous", ldap.SearchResult{Entries: []*ldap.Entry{entry, other}}, ErrInvalidCredentials},
		{"partial", ldap.SearchResult{Entries: []*ldap.Entry{entry}, Referrals: []string{"ldap://other"}}, ErrLDAPTransient},
	} {
		t.Run(tc.label, func(t *testing.T) {
			user, err := p.lookupUser(func(q *ldap.SearchRequest) (*ldap.SearchResult, error) {
				if q.BaseDN != "ou=users,dc=org" || q.Scope != ldap.ScopeWholeSubtree || q.SizeLimit != 2 ||
					q.Filter != `(&(uid=bob\2a\28ops\29)(enabled=TRUE))` {
					t.Errorf("wrong AI search: %s %d %s", q.BaseDN, q.Scope, q.Filter)
				}
				return &tc.result, nil
			}, dn, name)
			if !errors.Is(err, tc.want) || (user == nil) != (tc.want != nil) {
				t.Errorf("lookup: user=%v err=%v", user, err)
			}
		})
	}
	// Ordinary refresh and password verification still look up the DN.
	if _, err := p.lookupUser(func(q *ldap.SearchRequest) (*ldap.SearchResult, error) {
		if q.BaseDN != dn || q.Scope != ldap.ScopeBaseObject || q.Filter != "(objectClass=*)" {
			t.Errorf("changed non-AI lookup: %s %d %s", q.BaseDN, q.Scope, q.Filter)
		}
		return &ldap.SearchResult{Entries: []*ldap.Entry{entry}}, nil
	}, dn, ""); err != nil {
		t.Fatal(err)
	}
}

func TestLDAPInvestigationMembership(t *testing.T) {
	entry := ldap.NewEntry("cn=alice", map[string][]string{"memberof": {`CN=No\, Export,OU=groups`}})
	g, err := (&LDAPProvider{}).checkedGroups(nil, entry, entry.DN, true)
	if err != nil || len(g) != 1 || g[0] != "No, Export" {
		t.Error("lost deny group", g, err)
	}
	p := &LDAPProvider{config: LDAPProviderConfig{GroupBaseDN: "dc=example", GroupFilter: "(member={0})", GroupNameAttr: "cn"}}
	for _, entry := range []*ldap.Entry{
		ldap.NewEntry("cn=alice", nil),
		ldap.NewEntry("cn=alice", map[string][]string{"memberOf": {"cn=dev", "invalid"}}),
		ldap.NewEntry("cn=alice", map[string][]string{"memberOf;range=0-1499": {"cn=dev"}}),
	} {
		groups, err := p.checkedGroups(func(*ldap.SearchRequest) (*ldap.SearchResult, error) { return nil, errors.New("directory unavailable") }, entry, entry.DN, true)
		if !errors.Is(err, ErrLDAPTransient) || len(groups) != 0 {
			t.Fatal("incomplete group lookup accepted")
		}
	}
}

// TestClassifyLDAPError pins the error classification contract that
// drives the refresh handler's fail-closed vs fail-open-with-grace
// decision. The full LDAPProvider.Revalidate path requires a live
// directory and is exercised in the homelab soak; the classifier itself
// is pure logic and worth a regression test in isolation. Audit finding
// P2-3 (2026-05-22) — see ldap.go for the security context.
func TestClassifyLDAPError(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		wantIs  error // sentinel the result should match via errors.Is
		wantNil bool
	}{
		{
			name:    "nil input maps to nil",
			err:     nil,
			wantNil: true,
		},
		{
			name:   "NoSuchObject is a definitive rejection",
			err:    ldap.NewError(ldap.LDAPResultNoSuchObject, errors.New("entry missing")),
			wantIs: ErrInvalidCredentials,
		},
		{
			name:   "InvalidCredentials from the directory is transient (service-account problem, not per-user)",
			err:    ldap.NewError(ldap.LDAPResultInvalidCredentials, errors.New("bad bind")),
			wantIs: ErrLDAPTransient,
		},
		{
			name:   "ServerDown is transient",
			err:    ldap.NewError(ldap.ErrorNetwork, errors.New("connection refused")),
			wantIs: ErrLDAPTransient,
		},
		{
			name:   "Operations error from the directory is transient",
			err:    ldap.NewError(ldap.LDAPResultOperationsError, errors.New("internal")),
			wantIs: ErrLDAPTransient,
		},
		{
			name:   "Arbitrary non-ldap error is transient",
			err:    errors.New("dial tcp: i/o timeout"),
			wantIs: ErrLDAPTransient,
		},
		{
			name:   "Wrapped LDAP NoSuchObject is still definitive",
			err:    fmt.Errorf("search failed: %w", ldap.NewError(ldap.LDAPResultNoSuchObject, errors.New("gone"))),
			wantIs: ErrInvalidCredentials,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyLDAPError(tc.err)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil, got %v", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("expected error matching %v, got nil", tc.wantIs)
			}
			if !errors.Is(got, tc.wantIs) {
				t.Fatalf("expected errors.Is(%v, %v) to be true", got, tc.wantIs)
			}
		})
	}
}

// TestClassifyUserBindError pins how step-up reads a failed bind as the
// user: a wrong password or an unknown DN is the user's answer being wrong;
// anything else is the directory failing, which the handler reports as
// unavailable instead of as an incorrect password.
func TestClassifyUserBindError(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		wantIs error
	}{
		{"wrong password", ldap.NewError(ldap.LDAPResultInvalidCredentials, errors.New("bad")), ErrInvalidCredentials},
		{"unknown DN", ldap.NewError(ldap.LDAPResultNoSuchObject, errors.New("gone")), ErrInvalidCredentials},
		{"malformed DN", ldap.NewError(ldap.LDAPResultInvalidDNSyntax, errors.New("syntax")), ErrInvalidCredentials},
		{"server busy", ldap.NewError(ldap.LDAPResultBusy, errors.New("busy")), ErrLDAPTransient},
		{"network", ldap.NewError(ldap.ErrorNetwork, errors.New("reset")), ErrLDAPTransient},
		{"timeout", errors.New("i/o timeout"), ErrLDAPTransient},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyUserBindError(tc.err); !errors.Is(got, tc.wantIs) {
				t.Fatalf("classifyUserBindError(%v) = %v, want %v", tc.err, got, tc.wantIs)
			}
		})
	}
}

// VerifyPassword refuses an empty DN or password before any IO (an empty
// password would be an anonymous bind), and reports an unreachable
// directory as transient, not as a wrong password.
func TestLDAPProvider_VerifyPassword(t *testing.T) {
	p := NewLDAPProvider(LDAPProviderConfig{ID: "ldap-corp", URL: "ldaps://127.0.0.1:1"}, testLogger())
	const dn = "uid=bob,dc=example,dc=com"
	if _, err := p.VerifyPassword(t.Context(), "", "pw"); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("empty DN: err = %v, want ErrInvalidCredentials", err)
	}
	if _, err := p.VerifyPassword(t.Context(), dn, ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Errorf("empty password: err = %v, want ErrInvalidCredentials", err)
	}
	if _, err := p.VerifyPassword(t.Context(), dn, "pw"); !errors.Is(err, ErrLDAPTransient) {
		t.Errorf("unreachable directory: err = %v, want ErrLDAPTransient", err)
	}
}

// TestLDAPProvider_Revalidate_EmptyDN exercises the only Revalidate
// branch that doesn't require a live LDAP server: an empty DN must
// short-circuit to ErrInvalidCredentials before any IO. Anything else
// would either depend on the directory or on a mock we don't have.
func TestLDAPProvider_Revalidate_EmptyDN(t *testing.T) {
	p := &LDAPProvider{config: LDAPProviderConfig{ID: "ldap-corp"}, logger: testLogger()}
	if _, err := p.Revalidate(t.Context(), ""); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("expected ErrInvalidCredentials for empty DN, got %v", err)
	}
}
