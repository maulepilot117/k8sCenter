package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
)

// stepUpBegin begins a passkey step-up for the session token belongs to.
func stepUpBegin(t *testing.T, p *passkeyLogin, token string) (string, *protocol.CredentialAssertion) {
	t.Helper()
	w := serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey/begin", token, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("step-up begin: %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("begin Cache-Control = %q; want no-store", got)
	}
	var resp struct {
		Data struct {
			CeremonyID string                       `json:"ceremonyId"`
			Options    protocol.CredentialAssertion `json:"options"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Data.CeremonyID == "" {
		t.Fatalf("begin response %s: %v", w.Body.String(), err)
	}
	return resp.Data.CeremonyID, &resp.Data.Options
}

func stepUpFinish(t *testing.T, p *passkeyLogin, token, ceremonyID string, credential []byte) *httptest.ResponseRecorder {
	t.Helper()
	body := passkeytest.MustJSON(t, map[string]any{"ceremonyId": ceremonyID, "credential": json.RawMessage(credential)})
	return serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey/finish", token, string(body)))
}

// Covers KTD8 for passkey accounts: re-verifying with the account's passkey
// opens a passkey window for the caller's session, which a guarded route
// then accepts, and the success is audited.
func TestStepUpPasskey_OpensWindow(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)
	assertStepUpRequired(t, serve(p.srv, authedRequest(http.MethodPut, "/api/v1/settings", token, `{}`)), auth.StepUpMethodPasskey)

	id, assertion := stepUpBegin(t, p, token)
	w := stepUpFinish(t, p, token, id, p.signer.Get(t, assertion))
	if w.Code != http.StatusOK {
		t.Fatalf("finish: %d %s", w.Code, w.Body.String())
	}
	var status struct {
		Data stepUpStatus `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if !status.Data.Active || status.Data.Method != auth.StepUpMethodPasskey || strings.Join(status.Data.Methods, ",") != auth.StepUpMethodPasskey {
		t.Errorf("status = %+v; want an active passkey window", status.Data)
	}
	if g, ok := activeGrant(t, p.srv, token); !ok || g.Method != auth.StepUpMethodPasskey || g.Subject != p.userID {
		t.Errorf("grant = %+v (%v); want alice's passkey window", g, ok)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("finish Cache-Control = %q; want no-store", got)
	}
	// With the window the request reaches the handler, which answers that
	// the user does not exist.
	if w := serve(p.srv, authedRequest(http.MethodDelete, "/api/v1/users/some-id", token, "")); w.Code != http.StatusNotFound {
		t.Errorf("guarded route with a passkey window = %d %s; want the handler's 404", w.Code, w.Body.String())
	}
	var audited bool
	for _, e := range p.audit.snapshot() {
		if e.Action == audit.ActionStepUp && e.Result == audit.ResultSuccess && e.User == "alice" && e.Detail == "method: passkey" {
			audited = true
		}
	}
	if !audited {
		t.Error("the passkey step-up was not audited as a success")
	}
}

// Covers R24/R22 for step-up: another origin, a passkey that is not the
// account's, a ceremony begun by another session and an unknown ceremony are
// refused with 403 step_up_failed, open no window and are audited.
func TestStepUpPasskey_Failures(t *testing.T) {
	cases := map[string]func(t *testing.T, p *passkeyLogin, token string) *httptest.ResponseRecorder{
		"another origin": func(t *testing.T, p *passkeyLogin, token string) *httptest.ResponseRecorder {
			id, assertion := stepUpBegin(t, p, token)
			forged := *p.signer
			forged.Origin = "https://evil.example.com"
			return stepUpFinish(t, p, token, id, forged.Get(t, assertion))
		},
		"a passkey that is not the account's": func(t *testing.T, p *passkeyLogin, token string) *httptest.ResponseRecorder {
			id, assertion := stepUpBegin(t, p, token)
			stranger := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
			stranger.UserHandle = p.signer.UserHandle
			return stepUpFinish(t, p, token, id, stranger.Get(t, assertion))
		},
		"a ceremony begun by another session": func(t *testing.T, p *passkeyLogin, token string) *httptest.ResponseRecorder {
			other := passkeyAccessToken(t, p) // a second sign-in session
			id, assertion := stepUpBegin(t, p, other)
			return stepUpFinish(t, p, token, id, p.signer.Get(t, assertion))
		},
		"an unknown ceremony": func(t *testing.T, p *passkeyLogin, token string) *httptest.ResponseRecorder {
			_, assertion := stepUpBegin(t, p, token)
			return stepUpFinish(t, p, token, "ceremony-999", p.signer.Get(t, assertion))
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			p := newPasskeyLogin(t, false)
			token := passkeyAccessToken(t, p)
			w := run(t, p, token)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"step_up_failed"`) {
				t.Fatalf("finish = %d %s; want 403 step_up_failed", w.Code, w.Body.String())
			}
			if _, ok := activeGrant(t, p.srv, token); ok {
				t.Error("a failed passkey step-up opened a window")
			}
			if e := p.lastAudit(t); e.Action != audit.ActionStepUp || e.Result != audit.ResultFailure || e.User != "alice" {
				t.Errorf("audit = %+v; want a step-up failure for alice", e)
			}
		})
	}
}

// Covers KTD16 for step-up: a device-bound passkey whose counter went
// backwards opens no window, and the audit says the key may be a copy.
func TestStepUpPasskey_CounterRegression(t *testing.T) {
	p := newPasskeyLogin(t, true)
	p.signer.Counter = 5
	token := passkeyAccessToken(t, p)
	p.signer.Counter = 3
	id, assertion := stepUpBegin(t, p, token)
	if w := stepUpFinish(t, p, token, id, p.signer.Get(t, assertion)); w.Code != http.StatusForbidden {
		t.Fatalf("finish = %d %s; want 403", w.Code, w.Body.String())
	}
	if e := p.lastAudit(t); e.Result != audit.ResultFailure || !strings.Contains(e.Detail, "may have been copied") {
		t.Errorf("audit = %+v; want a failure naming a possible copy", e)
	}
}

// Covers KTD8 the other way: an account whose strongest method is not a
// passkey is refused with 400 naming its method, and a token without a
// session id must sign in again.
func TestStepUpPasskey_RefusedForOtherAccounts(t *testing.T) {
	p := newPasskeyLogin(t, false)
	bob, err := p.srv.LocalAuth.CreateUser(context.Background(), "bob", "password1234", []string{"viewer"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.epochs.set(bob.ID, 0, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"bob","password":"password1234"}`))
	req.Header.Set("Content-Type", "application/json")
	w := serve(p.srv, req)
	var login struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &login) != nil {
		t.Fatalf("bob's sign-in: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/begin", "/finish"} {
		w := serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey"+path, login.Data.AccessToken, `{"ceremonyId":"ceremony-1","credential":{}}`))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"step_up_method_unavailable"`) || !strings.Contains(w.Body.String(), `["password"]`) {
			t.Errorf("bob %s = %d %s; want 400 naming the password method", path, w.Code, w.Body.String())
		}
	}

	// At the account's current epoch, so only the missing session id is
	// wrong with it.
	noSession, err := p.srv.TokenManager.IssueAccessToken(&auth.User{
		ID: p.userID, Username: "alice", Provider: "local", Roles: []string{"admin"}, SessionEpoch: p.epoch,
	})
	if err != nil {
		t.Fatal(err)
	}
	if w := serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey/begin", noSession, "")); w.Code != http.StatusUnauthorized {
		t.Errorf("begin without a session id = %d; want 401", w.Code)
	}
}

// Covers KTD10/AE13: passkey step-up spends the per-user step-up allowance,
// one attempt per begin.
func TestStepUpPasskey_SharesStepUpLimiter(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)
	for i := range 5 {
		if w := serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey/begin", token, "")); w.Code != http.StatusOK {
			t.Fatalf("begin %d = %d %s; want 200", i+1, w.Code, w.Body.String())
		}
	}
	if w := serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey/begin", token, "")); w.Code != http.StatusTooManyRequests {
		t.Errorf("begin 6 = %d; want 429", w.Code)
	}
	// The allowance spent is the one every step-up method shares.
	if allowed, _ := p.srv.RateLimiter.CheckKey(strings.ToLower("stepup:local:" + p.userID)); allowed {
		t.Error("passkey step-up did not spend the shared step-up allowance")
	}
}

// When the caller's passkeys cannot be read, passkey step-up answers 503
// rather than guessing whether the account may use it.
func TestStepUpPasskey_MethodsUnreadable(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)
	users := auth.NewMemoryUserStore()
	svc, err := passkey.New(passkey.Config{RPID: loginRPID, Origins: []string{loginOrigin}, DisplayName: "k8sCenter"},
		failingPasskeyList{passkeytest.NewStore(users)}, users)
	if err != nil {
		t.Fatal(err)
	}
	p.srv.Passkeys = svc
	for _, path := range []string{"/begin", "/finish"} {
		w := serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey"+path, token, `{"ceremonyId":"ceremony-1","credential":{}}`))
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s = %d %s; want 503", path, w.Code, w.Body.String())
		}
	}
}

// Without auth.passkeys the step-up passkey routes do not exist.
func TestStepUpPasskey_AbsentWithoutPasskeys(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	for _, path := range []string{"/begin", "/finish"} {
		if w := serve(srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey"+path, token, `{}`)); w.Code != http.StatusNotFound {
			t.Errorf("%s = %d; want 404", path, w.Code)
		}
	}
}

// passkeyHolderList is a passkey store in which every account holds one
// passkey.
type passkeyHolderList struct{ *passkeytest.Store }

func (passkeyHolderList) ListPasskeys(_ context.Context, userID string) ([]auth.PasskeyCredential, error) {
	return []auth.PasskeyCredential{{UserID: userID}}, nil
}

// The exec socket's step-up refusal names the account's strongest method,
// and a shell is refused, unopened, when the methods cannot be read.
func TestWSExec_StepUpMethodsFromStore(t *testing.T) {
	users := auth.NewMemoryUserStore()
	cfg := passkey.Config{RPID: loginRPID, Origins: []string{loginOrigin}, DisplayName: "k8sCenter"}
	holder, err := passkey.New(cfg, passkeyHolderList{passkeytest.NewStore(users)}, users)
	if err != nil {
		t.Fatal(err)
	}
	unreadable, err := passkey.New(cfg, failingPasskeyList{passkeytest.NewStore(users)}, users)
	if err != nil {
		t.Fatal(err)
	}

	e := newWSExecTest(t, resources.NewAlwaysAllowAccessChecker())
	e.srv.Passkeys = holder
	tok, _ := e.sessionToken(t, true)
	msg := wsFirstFrame(t, e.url, "", map[string]any{"token": tok, "clusterId": "local"})
	if methods, _ := msg["methods"].([]any); msg["reason"] != stepUpRequiredReason || len(methods) != 1 || methods[0] != auth.StepUpMethodPasskey {
		t.Errorf("frame = %v; want a step-up refusal naming [passkey]", msg)
	}

	e = newWSExecTest(t, resources.NewAlwaysAllowAccessChecker())
	e.srv.Passkeys = unreadable
	tok, _ = e.sessionToken(t, true)
	msg = wsFirstFrame(t, e.url, "", map[string]any{"token": tok, "clusterId": "local"})
	if msg["type"] != "error" || msg["reason"] != nil || !strings.Contains(msg["message"].(string), "could not check identity confirmation") {
		t.Errorf("frame = %v; want the could-not-check error", msg)
	}
	if n := e.builds.Load(); n != 0 {
		t.Errorf("built %d executors; want 0", n)
	}
}

// A failed passkey step-up answers with the one body and logs which check
// failed for the signed-in account.
func TestStepUpPasskey_VerificationFailureLogsTheReason(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)
	last := logRefusals(p.srv)

	id, assertion := stepUpBegin(t, p, token)
	if w := stepUpFinish(t, p, token, id, p.wrongOrigin().Get(t, assertion)); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "elsewhere") {
		t.Errorf("step-up from another origin = %d %s; want 403 naming no reason", w.Code, w.Body.String())
	}
	if line := last(); line.Level != "WARN" || line.Ceremony != "step-up" || line.User != "alice" ||
		!strings.Contains(line.Reason, loginOrigin) || !strings.Contains(line.Reason, "https://elsewhere.example.com") {
		t.Errorf("log line = %+v; want a warning for alice's step-up naming both origins", line)
	}
}
