package recovery

import (
	"bytes"
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	appstore "github.com/kubecenter/kubecenter/internal/store"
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

// fakePolicy is the require-passkeys policy; readErr and updateErr fail
// those calls.
type fakePolicy struct {
	on                 bool
	readErr, updateErr error
	updates            []appstore.AppSettings
}

func (p *fakePolicy) RequirePasskeys(context.Context) (bool, error) { return p.on, p.readErr }

func (p *fakePolicy) Update(_ context.Context, patch appstore.AppSettings) error {
	p.updates = append(p.updates, patch)
	if p.updateErr != nil {
		return p.updateErr
	}
	if patch.RequirePasskeys != nil {
		p.on = *patch.RequirePasskeys
	}
	return nil
}

// failingLinks refuses to end links.
type failingLinks struct{}

func (failingLinks) SupersedeEnrollmentLinks(context.Context, string) (int64, error) {
	return 0, errors.New("database unavailable")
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
	policy *fakePolicy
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
	rec, policy := &recordingAudit{}, &fakePolicy{}
	f := &fixture{
		deps: Deps{Users: testUsers{store.Users(), store}, Local: local, Links: store, Policy: policy,
			Audit: rec, ClusterID: "local"},
		audit: rec, policy: policy, store: store, local: local, svc: svc,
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

// A one-time password ends the account's unused enrollment links, so a link
// an earlier run printed, on a hostname the operator distrusts, stops
// working.
func TestRecover_OneTimePasswordEndsLinks(t *testing.T) {
	for _, opts := range []Options{{OneTimePassword: true}, {}} {
		f := newFixture(t, opts.OneTimePassword)
		ctx := context.Background()
		earlier, _, err := f.svc.IssueEnrollmentLink(ctx, f.rootID, auth.LinkPurposeRecovery, Actor)
		if err != nil {
			t.Fatal(err)
		}

		res, err := Recover(ctx, f.deps, "root", opts)
		if err != nil {
			t.Fatalf("%+v: Recover: %v", opts, err)
		}
		if res.Password == "" || res.LinksEnded != 1 {
			t.Errorf("%+v: result = %+v; want a password that ended one link", opts, res)
		}
		if _, _, err := f.svc.BeginEnrollment(ctx, earlier); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
			t.Errorf("%+v: the earlier link = %v; want it ended", opts, err)
		}
		if e := f.onlyAudit(t); !strings.Contains(e.Detail, "; 1 unused enrollment links ended") {
			t.Errorf("%+v: audit detail = %q; want the ended link counted", opts, e.Detail)
		}
	}
}

// Under the require-passkeys policy a password signs in only to enroll a
// passkey, and that session cannot correct the hostname, so
// --one-time-password turns the policy off and says so.
func TestRecover_ForcedOneTimePasswordTurnsPolicyOff(t *testing.T) {
	f := newFixture(t, true)
	f.policy.on = true
	res, err := Recover(context.Background(), f.deps, "root", Options{OneTimePassword: true})
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if !res.PolicyTurnedOff || f.policy.on {
		t.Errorf("result = %+v, policy on = %v; want the policy turned off", res, f.policy.on)
	}
	off := false
	if p := f.policy.updates; len(p) != 1 || !reflect.DeepEqual(p[0], appstore.AppSettings{RequirePasskeys: &off}) {
		t.Errorf("policy updates = %+v; want one patch that turns only the policy off", p)
	}
	if e := f.onlyAudit(t); !strings.HasSuffix(e.Detail, "; asked for with --one-time-password; require-passkeys policy turned off") {
		t.Errorf("audit detail = %q; want it to name the policy change", e.Detail)
	}
	var b bytes.Buffer
	Write(&b, res)
	if !strings.Contains(b.String(), "The require-passkeys policy was on. It is now off") ||
		!strings.Contains(b.String(), "turn the policy back on there") {
		t.Errorf("output %q; want the policy change and how to undo it", b.String())
	}

	// A policy already off is left alone, and so is the policy when the
	// password was not asked for (no hostname is in force, so it has no
	// effect).
	for name, tc := range map[string]struct {
		on, available bool
		opts          Options
	}{
		"already off":   {false, true, Options{OneTimePassword: true}},
		"not asked for": {true, false, Options{}},
	} {
		f := newFixture(t, tc.available)
		f.policy.on = tc.on
		res, err := Recover(context.Background(), f.deps, "root", tc.opts)
		if err != nil || res.PolicyTurnedOff || len(f.policy.updates) != 0 || f.policy.on != tc.on {
			t.Errorf("%s: Recover = %+v, %v, updates %+v; want the policy untouched", name, res, err, f.policy.updates)
		}
		if strings.Contains(f.onlyAudit(t).Detail, "policy") {
			t.Errorf("%s: audit detail %q names the policy", name, f.audit.entries[0].Detail)
		}
	}
}

// When the policy cannot be read or turned off, no password is set; when a
// later step fails after the policy went off, the error and the audit row
// say it went off.
func TestRecover_ForcedOneTimePasswordFailures(t *testing.T) {
	ctx := context.Background()
	for name, set := range map[string]func(*fixture){
		"read fails":   func(f *fixture) { f.policy.readErr = errors.New("database unavailable") },
		"update fails": func(f *fixture) { f.policy.on, f.policy.updateErr = true, errors.New("database unavailable") },
	} {
		f := newFixture(t, true)
		set(f)
		before := f.epoch(t, f.rootID)
		if _, err := Recover(ctx, f.deps, "root", Options{OneTimePassword: true}); err == nil || !strings.Contains(err.Error(), "require-passkeys policy") {
			t.Errorf("%s: Recover = %v; want a policy error", name, err)
		}
		if !f.signsIn("root", "password1234") || f.epoch(t, f.rootID) != before {
			t.Errorf("%s: a failed recovery changed root's account", name)
		}
		if e := f.onlyAudit(t); e.Result != audit.ResultFailure {
			t.Errorf("%s: audit row = %+v; want a failure", name, e)
		}
	}

	f := newFixture(t, true)
	f.policy.on = true
	f.deps.Links = failingLinks{}
	_, err := Recover(ctx, f.deps, "root", Options{OneTimePassword: true})
	if err == nil || !strings.Contains(err.Error(), "the require-passkeys policy was already turned off") {
		t.Errorf("Recover = %v; want an error saying the policy went off", err)
	}
	if !f.signsIn("root", "password1234") {
		t.Error("root's password changed though the links could not be ended")
	}
	if e := f.onlyAudit(t); e.Result != audit.ResultFailure || !strings.Contains(e.Detail, "already turned off") {
		t.Errorf("audit row = %+v; want a failure that records the policy change", e)
	}

	// Ending the sessions fails after the password was set and the policy
	// went off: the error and the failure row say both happened.
	f = newFixture(t, true)
	f.policy.on = true
	f.deps.Users = failingEpochUsers{f.deps.Users.(testUsers)}
	_, err = Recover(ctx, f.deps, "root", Options{OneTimePassword: true})
	if err == nil || !strings.Contains(err.Error(), "ending the account's sessions") ||
		!strings.Contains(err.Error(), "already done: one-time password set") ||
		!strings.Contains(err.Error(), "require-passkeys policy turned off") {
		t.Errorf("Recover = %v; want an epoch error naming the password and the policy change", err)
	}
	if e := f.onlyAudit(t); e.Result != audit.ResultFailure || !strings.Contains(e.Detail, "require-passkeys policy turned off") {
		t.Errorf("audit row = %+v; want a failure that records the policy change", e)
	}

	// The audit row cannot be written after the policy went off. A second
	// run finds the policy off and would not mention it, so this error must.
	f = newFixture(t, true)
	f.policy.on = true
	f.audit.err = errors.New("database unavailable")
	_, err = Recover(ctx, f.deps, "root", Options{OneTimePassword: true})
	if err == nil || !strings.Contains(err.Error(), "require-passkeys policy was turned off and stays off") {
		t.Errorf("Recover = %v; want the audit failure to say the policy went off", err)
	}
	if f.policy.on {
		t.Error("policy is on; want it off")
	}
	// Without a policy change the same failure does not mention one.
	f = newFixture(t, true)
	f.audit.err = errors.New("database unavailable")
	if _, err := Recover(ctx, f.deps, "root", Options{OneTimePassword: true}); err == nil || strings.Contains(err.Error(), "policy") {
		t.Errorf("Recover = %v; want an audit failure that names no policy change", err)
	}
}

// Setting the password fails after the policy went off and the unused
// links ended: the password, the sessions and the passkeys stay as they
// were, the links stay ended, and the error and the failure row say the
// policy went off.
func TestRecover_PasswordResetFailsAfterPolicyAndLinks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, true)
	f.policy.on = true
	earlier, _, err := f.svc.IssueEnrollmentLink(ctx, f.rootID, auth.LinkPurposeRecovery, Actor)
	if err != nil {
		t.Fatal(err)
	}
	f.deps.Local = auth.NewLocalProvider(failingResetStore{f.store.Users()}, slog.New(slog.DiscardHandler))
	before := f.epoch(t, f.rootID)

	_, err = Recover(ctx, f.deps, "root", Options{OneTimePassword: true})
	if err == nil || !strings.Contains(err.Error(), "setting the one-time password") ||
		!strings.Contains(err.Error(), "the require-passkeys policy was already turned off") {
		t.Errorf("Recover = %v; want a password error saying the policy went off", err)
	}
	if f.policy.on {
		t.Error("policy is on; want it left off")
	}
	if !f.signsIn("root", "password1234") || f.epoch(t, f.rootID) != before {
		t.Error("a failed password reset changed root's password or ended its sessions")
	}
	if _, _, err := f.svc.BeginEnrollment(ctx, earlier); !errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		t.Errorf("the earlier link = %v; want it ended before the reset failed", err)
	}
	if e := f.onlyAudit(t); e.Result != audit.ResultFailure || !strings.Contains(e.Detail, "already turned off") {
		t.Errorf("audit row = %+v; want a failure that records the policy change", e)
	}
}

// failingResetStore cannot set a password.
type failingResetStore struct{ auth.UserStore }

func (failingResetStore) ResetPasswordRemovingPasskeys(context.Context, string, string) (int, error) {
	return 0, errors.New("database unavailable")
}

// failingEpochUsers cannot end an account's sessions.
type failingEpochUsers struct{ testUsers }

func (failingEpochUsers) BumpSessionEpoch(context.Context, string) (int64, error) {
	return 0, errors.New("database unavailable")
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
	Write(&b, Result{Username: "root", Password: "pw-123456789", PasskeysRemoved: 2, LinksEnded: 1})
	for _, want := range []string{`credential for the admin account "root"`, "One-time password:\npw-123456789\n", "2 passkeys were removed", "1 unused enrollment links for the account no longer work"} {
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
