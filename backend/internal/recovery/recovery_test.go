package recovery

import (
	"bytes"
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
)

const (
	testRPID   = "kubecenter.example.com"
	testOrigin = "https://kubecenter.example.com"
)

// recordingAudit keeps the rows a recovery writes; err fails the write.
type recordingAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
	err     error
}

func (a *recordingAudit) Insert(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	a.entries = append(a.entries, e)
	return nil
}

// testUsers is the user store with PostgreSQL's password rules, plus the
// passkey store's session epochs.
type testUsers struct {
	auth.UserStore
	*passkeytest.Store
}

func (u testUsers) GetByUsername(ctx context.Context, username string) (*auth.UserRecord, error) {
	return u.UserStore.GetByUsername(ctx, username)
}

func (u testUsers) BumpSessionEpoch(ctx context.Context, id string) (int64, error) {
	return u.Store.BumpSessionEpoch(ctx, id)
}

// fixture is an install with an admin, root (password password1234), and a
// viewer, bob. svc is the passkey service, whether or not deps uses it.
type fixture struct {
	deps   Deps
	audit  *recordingAudit
	store  *passkeytest.Store
	local  *auth.LocalProvider
	svc    *passkey.Service
	signer *passkeytest.Authenticator
	rootID string
	bobID  string
}

func newFixture(t *testing.T, passkeysAvailable bool) *fixture {
	t.Helper()
	ctx := context.Background()
	users := auth.NewMemoryUserStore()
	store := passkeytest.NewStore(users)
	local := auth.NewLocalProvider(store.Users(), slog.New(slog.DiscardHandler))
	svc, err := passkey.New(passkey.Config{RPID: testRPID, Origins: []string{testOrigin}, DisplayName: "k8sCenter"}, store, users)
	if err != nil {
		t.Fatal(err)
	}
	root, err := local.CreateUser(ctx, "root", "password1234", []string{"admin"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := local.CreateUser(ctx, "bob", "password5678", []string{"viewer"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingAudit{}
	f := &fixture{
		deps:  Deps{Users: testUsers{store.Users(), store}, Local: local, Audit: rec, ClusterID: "local"},
		audit: rec, store: store, local: local, svc: svc,
		signer: passkeytest.NewAuthenticator(t, testRPID, testOrigin),
		rootID: root.ID, bobID: bob.ID,
	}
	if passkeysAvailable {
		f.deps.Passkeys, f.deps.Origin, f.deps.HostnameSource = svc, testOrigin+"/", SourceSettings
	}
	return f
}

// addPasskey registers a passkey for userID, which turns its password off.
func (f *fixture) addPasskey(t *testing.T, userID string) {
	t.Helper()
	ctx := context.Background()
	creation, id, err := f.svc.BeginRegistration(ctx, userID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.svc.FinishRegistration(ctx, id, f.signer.Create(t, creation), "Laptop"); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) epoch(t *testing.T, userID string) int64 {
	t.Helper()
	e, err := f.store.SessionEpoch(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (f *fixture) signsIn(username, password string) bool {
	_, err := f.local.Authenticate(context.Background(), auth.Credentials{Username: username, Password: password})
	return err == nil
}

// onlyAudit returns the only audit row, failing unless there is one.
func (f *fixture) onlyAudit(t *testing.T) audit.Entry {
	t.Helper()
	if len(f.audit.entries) != 1 {
		t.Fatalf("audit rows = %+v; want one", f.audit.entries)
	}
	e := f.audit.entries[0]
	if e.User != Actor || e.Action != audit.ActionAdminRecovery || e.ResourceKind != "User" || e.ClusterID != "local" {
		t.Errorf("audit row = %+v; want an admin recovery by %s", e, Actor)
	}
	return e
}

// Covers R14 and F6 with passkeys available: the admin gets a one-hour
// link on the configured origin that supersedes any earlier one and
// registers a passkey; their sessions end; the run is audited without the
// token.
func TestRecover_IssuesLink(t *testing.T) {
	f := newFixture(t, true)
	ctx := context.Background()
	earlier, _, err := f.svc.IssueEnrollmentLink(ctx, f.rootID, auth.LinkPurposeEnroll, "admin")
	if err != nil {
		t.Fatal(err)
	}
	before := f.epoch(t, f.rootID)

	res, err := Recover(ctx, f.deps, "root", Options{})
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	token, ok := strings.CutPrefix(res.Link, testOrigin+"/enroll#")
	if !ok || token == "" || res.Password != "" || res.Username != "root" {
		t.Fatalf("result = %+v; want a link on %s", res, testOrigin)
	}
	if ttl := time.Until(res.ExpiresAt); ttl <= 59*time.Minute || ttl > time.Hour {
		t.Errorf("link expires in %v; want an hour", ttl)
	}
	if f.epoch(t, f.rootID) != before+1 {
		t.Errorf("epoch = %d; want %d, ending root's sessions", f.epoch(t, f.rootID), before+1)
	}
	if _, _, err := f.svc.BeginEnrollment(ctx, earlier); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("the earlier link = %v; want it superseded", err)
	}
	if res.Origin != testOrigin || res.HostnameSource != SourceSettings {
		t.Errorf("link origin %q from %q; want %s, %s", res.Origin, res.HostnameSource, testOrigin, SourceSettings)
	}
	e := f.onlyAudit(t)
	if e.Result != audit.ResultSuccess || e.ResourceName != "root" ||
		!strings.Contains(e.Detail, "recovery link issued on "+testOrigin+" (hostname "+SourceSettings+")") ||
		strings.Contains(e.Detail, token) {
		t.Errorf("audit row = %+v; want a success naming the link's origin and hostname source but not its token", e)
	}

	creation, id, err := f.svc.BeginEnrollment(ctx, token)
	if err != nil {
		t.Fatalf("BeginEnrollment: %v", err)
	}
	if _, _, err := f.svc.FinishEnrollment(ctx, token, id, f.signer.Create(t, creation), "Recovered"); err != nil {
		t.Errorf("redeeming the recovery link: %v", err)
	}
}

// Covers R14 and KTD4 with passkeys unavailable: the admin's passkeys are
// deleted and they sign in with a one-time password; their sessions end;
// the run is audited without the password.
func TestRecover_SetsOneTimePassword(t *testing.T) {
	f := newFixture(t, false)
	ctx := context.Background()
	f.addPasskey(t, f.rootID)
	before := f.epoch(t, f.rootID)

	res, err := Recover(ctx, f.deps, "root", Options{})
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if len(res.Password) != 24 || res.Link != "" || res.PasskeysRemoved != 1 {
		t.Fatalf("result = %+v; want a 24-character password replacing one passkey", res)
	}
	if !f.signsIn("root", res.Password) {
		t.Error("root cannot sign in with the one-time password")
	}
	if list, _ := f.store.ListPasskeys(ctx, f.rootID); len(list) != 0 {
		t.Errorf("passkeys = %+v; want them deleted", list)
	}
	// One bump for removing the passkeys, one for the recovery.
	if got := f.epoch(t, f.rootID); got != before+2 {
		t.Errorf("epoch = %d; want %d", got, before+2)
	}
	e := f.onlyAudit(t)
	if e.Result != audit.ResultSuccess || e.Detail != "one-time password set; 1 passkeys removed" {
		t.Errorf("audit row = %+v; want the password set, without the password", e)
	}

	// Two runs give two passwords; only the latest works.
	again, err := Recover(ctx, f.deps, "root", Options{})
	if err != nil || again.Password == res.Password || f.signsIn("root", res.Password) || !f.signsIn("root", again.Password) {
		t.Errorf("second recovery = %+v, %v; want a new password replacing the first", again, err)
	}
}

// --one-time-password sets a password even while passkeys work, for an
// operator who does not trust the hostname a link would point at: no link
// is issued, the passkeys go, and the audit row says it was asked for.
func TestRecover_ForcedOneTimePassword(t *testing.T) {
	f := newFixture(t, true)
	ctx := context.Background()
	f.addPasskey(t, f.rootID)

	res, err := Recover(ctx, f.deps, "root", Options{OneTimePassword: true})
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if res.Link != "" || len(res.Password) != 24 || res.PasskeysRemoved != 1 {
		t.Fatalf("result = %+v; want a password replacing one passkey and no link", res)
	}
	if !f.signsIn("root", res.Password) {
		t.Error("root cannot sign in with the one-time password")
	}
	if e := f.onlyAudit(t); e.Detail != "one-time password set; 1 passkeys removed; asked for with --one-time-password" {
		t.Errorf("audit detail = %q; want it to say the password was asked for", e.Detail)
	}
}

// An account that is not an admin, or does not exist, is refused with no
// change and a failure row. So is a link with nowhere to point.
func TestRecover_Refusals(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, false)
	before := f.epoch(t, f.bobID)
	if _, err := Recover(ctx, f.deps, "bob", Options{}); !errors.Is(err, ErrNotAdmin) {
		t.Errorf("recovering bob = %v; want ErrNotAdmin", err)
	}
	if f.epoch(t, f.bobID) != before || !f.signsIn("bob", "password5678") {
		t.Error("a refused recovery changed bob's account")
	}
	if e := f.onlyAudit(t); e.Result != audit.ResultFailure || e.ResourceName != "bob" || e.Detail != ErrNotAdmin.Error() {
		t.Errorf("audit row = %+v; want bob's refusal", e)
	}

	f = newFixture(t, false)
	if _, err := Recover(ctx, f.deps, "nobody", Options{}); err == nil || !strings.Contains(err.Error(), `no local account is named "nobody"`) {
		t.Errorf("recovering nobody = %v; want no such account", err)
	}
	if e := f.onlyAudit(t); e.Result != audit.ResultFailure {
		t.Errorf("audit row = %+v; want a failure", e)
	}

	f = newFixture(t, true)
	f.deps.Origin = ""
	before = f.epoch(t, f.rootID)
	if _, err := Recover(ctx, f.deps, "root", Options{}); err == nil {
		t.Error("issued a link with no origin to point at")
	}
	if f.epoch(t, f.rootID) != before {
		t.Error("a failed recovery ended root's sessions")
	}
}

// A credential whose audit row cannot be written is not handed out.
func TestRecover_AuditFailureShowsNothing(t *testing.T) {
	for _, available := range []bool{true, false} {
		f := newFixture(t, available)
		f.audit.err = errors.New("database unavailable")
		res, err := Recover(context.Background(), f.deps, "root", Options{})
		if err == nil || res != (Result{}) {
			t.Errorf("passkeys %v: Recover = %+v, %v; want an error and no credential", available, res, err)
		}
	}
}

// opener returns an Opener that hands out d, or err, and the options it
// was opened with.
func opener(d Deps, err error) (Opener, *bool, *Options) {
	released, got := new(bool), new(Options)
	return func(_ context.Context, _ string, opts Options, _ io.Writer) (Deps, func(), error) {
		*got = opts
		if err != nil {
			return Deps{}, nil, err
		}
		return d, func() { *released = true }, nil
	}, released, got
}

// The command prints the credential with its warning to stdout only, exits
// non-zero for anything it refuses, and needs --username.
func TestRun(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, true)
	open, released, opened := opener(f.deps, nil)
	var stdout, stderr bytes.Buffer
	if code := run(ctx, []string{"--username", "root"}, &stdout, &stderr, open); code != 0 {
		t.Fatalf("exit = %d, stderr %q; want 0", code, stderr.String())
	}
	out := stdout.String()
	_, token, _ := strings.Cut(out, "/enroll#")
	token, _, _ = strings.Cut(token, "\n")
	if !strings.Contains(out, "WARNING: what follows is a credential") || token == "" {
		t.Errorf("stdout = %q; want the warning and the link", out)
	}
	// Where the link points, and why, so a lookalike is caught before the
	// link is handed over.
	if !strings.Contains(out, "The link is on "+testOrigin+", the passkey hostname "+SourceSettings+".") ||
		!strings.Contains(out, "run "+Command+" again with --one-time-password") {
		t.Errorf("stdout = %q; want the link's origin, where its hostname came from and the way out", out)
	}
	if strings.Contains(stderr.String(), token) {
		t.Errorf("stderr %q carries the token", stderr.String())
	}
	if !*released {
		t.Error("the database was not released")
	}
	if opened.OneTimePassword {
		t.Error("opened for a one-time password without --one-time-password")
	}

	// --one-time-password reaches both the opener (so it skips the
	// hostname) and the recovery (so it sets a password, not a link).
	f = newFixture(t, true)
	open, _, opened = opener(f.deps, nil)
	stdout.Reset()
	if code := run(ctx, []string{"--username", "root", "--one-time-password"}, &stdout, &stderr, open); code != 0 {
		t.Fatalf("--one-time-password: exit = %d, stderr %q; want 0", code, stderr.String())
	}
	if !opened.OneTimePassword || !strings.Contains(stdout.String(), "One-time password:") || strings.Contains(stdout.String(), "/enroll#") {
		t.Errorf("--one-time-password: opened with %+v, stdout %q; want a password and no link", *opened, stdout.String())
	}

	for name, tc := range map[string]struct {
		args []string
		err  error
		want int
	}{
		"no username":    {nil, nil, 2},
		"unknown flag":   {[]string{"--username", "root", "--force"}, nil, 2},
		"extra argument": {[]string{"--username", "root", "now"}, nil, 2},
		"not an admin":   {[]string{"--username", "bob"}, nil, 1},
		"cannot open":    {[]string{"--username", "root"}, errors.New("no database"), 1},
	} {
		open, _, _ := opener(newFixture(t, false).deps, tc.err)
		var stdout, stderr bytes.Buffer
		if code := run(ctx, tc.args, &stdout, &stderr, open); code != tc.want || stdout.Len() != 0 {
			t.Errorf("%s: exit %d, stdout %q; want %d and nothing printed", name, code, stdout.String(), tc.want)
		}
	}
}

// The password form of the output warns too and names what was removed.
func TestWrite_Password(t *testing.T) {
	var b bytes.Buffer
	Write(&b, Result{Username: "root", Password: "pw-123456789", PasskeysRemoved: 2})
	for _, want := range []string{`credential for the admin account "root"`, "One-time password:\npw-123456789\n", "2 passkeys were removed"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output %q lacks %q", b.String(), want)
		}
	}
}

// KTD13: the command loads the configuration and PostgreSQL only. It
// imports nothing that builds a Kubernetes client.
func TestNoKubernetesClient(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "recovery.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range file.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		if strings.HasPrefix(path, "k8s.io/") || strings.Contains(path, "/internal/k8s") || strings.HasSuffix(path, "/internal/server") {
			t.Errorf("recovery.go imports %s", path)
		}
	}
}
