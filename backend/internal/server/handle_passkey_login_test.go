package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
)

const (
	loginRPID   = "k8s.example.com"
	loginOrigin = "https://k8s.example.com"
)

// passkeyLogin is a server with passkeys configured and one account, alice,
// holding one passkey.
type passkeyLogin struct {
	srv    *Server
	audit  *recordingAuditLogger
	signer *passkeytest.Authenticator
	userID string
	epoch  int64
	// epochs is the session-epoch source; an account created later needs
	// an entry before it can sign in.
	epochs *stubEpochs
}

// newPasskeyLogin builds the server. deviceBound registers a passkey that
// cannot be synced (no backup flags) instead of a synced one.
func newPasskeyLogin(t *testing.T, deviceBound bool) *passkeyLogin {
	t.Helper()
	ctx := context.Background()
	base := testServer(t)
	users := auth.NewMemoryUserStore()
	local := auth.NewLocalProvider(users, base.Logger)
	registry := auth.NewProviderRegistry()
	registry.RegisterCredential("local", "Local Accounts", local)
	svc, err := passkey.New(passkey.Config{RPID: loginRPID, Origins: []string{loginOrigin}, DisplayName: "k8sCenter"},
		passkeytest.NewStore(users), users)
	if err != nil {
		t.Fatal(err)
	}
	epochs := &stubEpochs{epochs: map[string]int64{}}
	rec := &recordingAuditLogger{}
	srv := New(Deps{
		Config:         base.Config,
		Logger:         base.Logger,
		TokenManager:   base.TokenManager,
		TokenValidator: auth.NewTokenValidator(base.TokenManager, epochs),
		LocalAuth:      local,
		AuthRegistry:   registry,
		OIDCStateStore: base.OIDCStateStore,
		Sessions:       base.Sessions,
		AuditLogger:    rec,
		RateLimiter:    base.RateLimiter,
		Passkeys:       svc,
		ReadyFn:        func() bool { return true },
	})

	u, err := local.CreateUser(ctx, "alice", "password1234", []string{"admin"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	signer := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
	signer.BackupEligible, signer.BackupState = !deviceBound, !deviceBound
	creation, ceremony, err := svc.BeginRegistration(ctx, u.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, epoch, err := svc.FinishRegistration(ctx, ceremony, signer.Create(t, creation), "Laptop")
	if err != nil {
		t.Fatal(err)
	}
	epochs.set(u.ID, epoch, nil)
	return &passkeyLogin{srv: srv, audit: rec, signer: signer, userID: u.ID, epoch: epoch, epochs: epochs}
}

// post sends a passkey request the way the browser does; edit changes it
// first.
func (p *passkeyLogin) post(path string, body []byte, edit func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkey"+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	if edit != nil {
		edit(req)
	}
	w := httptest.NewRecorder()
	p.srv.Router.ServeHTTP(w, req)
	return w
}

func (p *passkeyLogin) begin(t *testing.T) (string, *protocol.CredentialAssertion) {
	t.Helper()
	w := p.post("/login/begin", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("begin: %d %s", w.Code, w.Body.String())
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

func (p *passkeyLogin) finish(t *testing.T, ceremonyID string, credential []byte) *httptest.ResponseRecorder {
	t.Helper()
	return p.post("/login/finish", passkeytest.MustJSON(t, map[string]any{
		"ceremonyId": ceremonyID, "credential": json.RawMessage(credential),
	}), nil)
}

// signIn runs a whole sign-in with signer.
func (p *passkeyLogin) signIn(t *testing.T, signer *passkeytest.Authenticator) *httptest.ResponseRecorder {
	t.Helper()
	id, assertion := p.begin(t)
	return p.finish(t, id, signer.Get(t, assertion))
}

func (p *passkeyLogin) lastAudit(t *testing.T) audit.Entry {
	t.Helper()
	entries := p.audit.snapshot()
	if len(entries) == 0 {
		t.Fatal("nothing was audited")
	}
	return entries[len(entries)-1]
}

// Covers F4: a verified passkey signs its account in like a password does,
// with an access token at the account's current epoch, a refresh cookie, an
// uncached response and an audited success.
func TestPasskeyLogin_SignsIn(t *testing.T) {
	p := newPasskeyLogin(t, false)
	w := p.signIn(t, p.signer)
	if w.Code != http.StatusOK {
		t.Fatalf("finish: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Data struct {
			AccessToken string `json:"accessToken"`
			ExpiresIn   int    `json:"expiresIn"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	claims, err := p.srv.TokenManager.ValidateAccessToken(resp.Data.AccessToken)
	if err != nil {
		t.Fatalf("access token: %v", err)
	}
	if claims.Subject != p.userID || claims.Username != "alice" || claims.Provider != "local" {
		t.Errorf("token is for %q/%q (%s); want alice", claims.Subject, claims.Username, claims.Provider)
	}
	if p.epoch == 0 || claims.SessionEpoch != p.epoch {
		t.Errorf("token epoch = %d; want the account's current epoch %d", claims.SessionEpoch, p.epoch)
	}
	if resp.Data.ExpiresIn != int(auth.AccessTokenLifetime.Seconds()) {
		t.Errorf("expiresIn = %d", resp.Data.ExpiresIn)
	}
	if !hasCookie(w, "refresh_token") {
		t.Error("no refresh cookie was set")
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
	e := p.lastAudit(t)
	if e.Action != audit.ActionLogin || e.Result != audit.ResultSuccess || e.User != "alice" || e.Detail != "passkey" {
		t.Errorf("audit = %+v; want a passkey sign-in success for alice", e)
	}
}

func hasCookie(w *httptest.ResponseRecorder, name string) bool {
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.Value != "" {
			return true
		}
	}
	return false
}

// Covers R22: an unknown passkey, another origin, a replayed or unknown
// ceremony and an account deleted mid-ceremony all get one 401 body, issue
// no tokens, and are audited as failures.
func TestPasskeyLogin_FailuresShareOneBody(t *testing.T) {
	cases := map[string]func(t *testing.T, p *passkeyLogin) *httptest.ResponseRecorder{
		"unknown passkey": func(t *testing.T, p *passkeyLogin) *httptest.ResponseRecorder {
			stranger := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
			stranger.UserHandle = p.signer.UserHandle
			return p.signIn(t, stranger)
		},
		"another origin": func(t *testing.T, p *passkeyLogin) *httptest.ResponseRecorder {
			forged := *p.signer
			forged.Origin = "https://evil.example.com"
			return p.signIn(t, &forged)
		},
		"replayed ceremony": func(t *testing.T, p *passkeyLogin) *httptest.ResponseRecorder {
			id, assertion := p.begin(t)
			response := p.signer.Get(t, assertion)
			if w := p.finish(t, id, response); w.Code != http.StatusOK {
				t.Fatalf("first finish: %d", w.Code)
			}
			return p.finish(t, id, response)
		},
		"unknown ceremony": func(t *testing.T, p *passkeyLogin) *httptest.ResponseRecorder {
			_, assertion := p.begin(t)
			return p.finish(t, "ceremony-999", p.signer.Get(t, assertion))
		},
		"account deleted after verification": func(t *testing.T, p *passkeyLogin) *httptest.ResponseRecorder {
			// The registry no longer finds alice, as after a delete that
			// lands between the ceremony verifying and tokens being minted.
			empty := auth.NewProviderRegistry()
			empty.RegisterCredential("local", "Local Accounts", auth.NewLocalProvider(auth.NewMemoryUserStore(), p.srv.Logger))
			p.srv.AuthRegistry = empty
			return p.signIn(t, p.signer)
		},
	}

	var want string
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			p := newPasskeyLogin(t, false)
			w := run(t, p)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d %s; want 401", w.Code, w.Body.String())
			}
			if want == "" {
				want = w.Body.String()
			} else if got := w.Body.String(); got != want {
				t.Errorf("body = %s; want the shared body %s", got, want)
			}
			if hasCookie(w, "refresh_token") || strings.Contains(w.Body.String(), "accessToken") {
				t.Error("a failed sign-in issued tokens")
			}
			if e := p.lastAudit(t); e.Action != audit.ActionLogin || e.Result != audit.ResultFailure || !strings.HasPrefix(e.Detail, "passkey") {
				t.Errorf("audit = %+v; want a passkey sign-in failure", e)
			}
		})
	}
}

// Covers KTD16 through HTTP: a counter that went backwards signs in with an
// audited warning on a synced passkey, and is refused, naming the account in
// the audit, on a device-bound one.
func TestPasskeyLogin_CounterRegression(t *testing.T) {
	for _, tc := range []struct {
		name        string
		deviceBound bool
		status      int
		result      audit.Result
		detail      string
	}{
		{"synced passkey", false, http.StatusOK, audit.ResultSuccess, "synced passkey"},
		{"device-bound passkey", true, http.StatusUnauthorized, audit.ResultFailure, "may have been copied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPasskeyLogin(t, tc.deviceBound)
			p.signer.Counter = 5
			if w := p.signIn(t, p.signer); w.Code != http.StatusOK {
				t.Fatalf("first sign-in: %d %s", w.Code, w.Body.String())
			}
			p.signer.Counter = 3
			w := p.signIn(t, p.signer)
			if w.Code != tc.status {
				t.Fatalf("status = %d %s; want %d", w.Code, w.Body.String(), tc.status)
			}
			e := p.lastAudit(t)
			if e.Result != tc.result || e.User != "alice" || !strings.Contains(e.Detail, tc.detail) {
				t.Errorf("audit = %+v; want %s for alice mentioning %q", e, tc.result, tc.detail)
			}
		})
	}
}

// Covers KTD10's header rule: a POST a cross-site form could send (no
// X-Requested-With, or a non-JSON content type) is refused on both routes.
func TestPasskeyLogin_RefusesCrossSiteRequests(t *testing.T) {
	p := newPasskeyLogin(t, false)
	for _, tc := range []struct {
		name   string
		edit   func(*http.Request)
		status int
	}{
		{"no X-Requested-With", func(r *http.Request) { r.Header.Del("X-Requested-With") }, http.StatusForbidden},
		{"form encoded", func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }, http.StatusUnsupportedMediaType},
		{"text/plain", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
		{"no content type", func(r *http.Request) { r.Header.Del("Content-Type") }, http.StatusUnsupportedMediaType},
		{"json with charset", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8") }, http.StatusOK},
	} {
		for _, path := range []string{"/login/begin", "/login/finish"} {
			want := tc.status
			if want == http.StatusOK && path == "/login/finish" {
				want = http.StatusBadRequest // accepted, then the empty body is refused
			}
			if w := p.post(path, nil, tc.edit); w.Code != want {
				t.Errorf("%s %s: status = %d %s; want %d", tc.name, path, w.Code, w.Body.String(), want)
			}
		}
	}
}

// A finish request that is not a ceremony id and a credential is a bad
// request, never a verification failure or a server error.
func TestPasskeyLogin_MalformedFinish(t *testing.T) {
	p := newPasskeyLogin(t, false)
	for name, body := range map[string]string{
		"not JSON":          `ceremonyId=x`,
		"no ceremony id":    `{"credential":{}}`,
		"no credential":     `{"ceremonyId":"ceremony-1"}`,
		"NUL in ceremony":   `{"ceremonyId":"ceremony-1\u0000","credential":{}}`,
		"non-ASCII id":      `{"ceremonyId":"cérémonie","credential":{}}`,
		"overlong ceremony": `{"ceremonyId":"` + strings.Repeat("a", maxCeremonyIDLen+1) + `","credential":{}}`,
	} {
		if w := p.post("/login/finish", []byte(body), nil); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d %s; want 400", name, w.Code, w.Body.String())
		}
	}
	if w := p.post("/login/finish", []byte(`{"ceremonyId":"`+strings.Repeat("a", maxCeremonyIDLen)+`","credential":{}}`), nil); w.Code != http.StatusUnauthorized {
		t.Errorf("longest ceremony id: status = %d; want 401 (accepted, then unknown)", w.Code)
	}
}

// Covers KTD10's limiter: passkey requests have their own 30-a-minute bucket
// per IP, refused requests spend it too, and it is not the sign-in bucket.
func TestPasskeyLogin_OwnRateLimit(t *testing.T) {
	p := newPasskeyLogin(t, false)
	for i := range PasskeyCeremonyRate {
		if w := p.post("/login/begin", nil, func(r *http.Request) { r.Header.Del("X-Requested-With") }); w.Code != http.StatusForbidden {
			t.Fatalf("request %d: status = %d; want 403", i+1, w.Code)
		}
	}
	if w := p.post("/login/begin", nil, nil); w.Code != http.StatusTooManyRequests {
		t.Fatalf("request %d: status = %d; want 429", PasskeyCeremonyRate+1, w.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"username":"alice","password":"wrong-password"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.srv.Router.ServeHTTP(w, req)
	if w.Code == http.StatusTooManyRequests {
		t.Error("passkey requests spent the password sign-in bucket")
	}
}

// Without auth.passkeys there is no passkey route at all.
func TestPasskeyLogin_AbsentWithoutPasskeys(t *testing.T) {
	srv := testServer(t)
	for _, path := range []string{"/login/begin", "/login/finish"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/passkey"+path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		w := httptest.NewRecorder()
		srv.Router.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d; want 404", path, w.Code)
		}
	}
}

// passkeyRefusal is the warning logPasskeyRefusal writes.
type passkeyRefusal struct {
	Level, Ceremony, User, Reason string
}

// logRefusals sends srv's log to a buffer and returns a reader for the last
// "passkey verification failed" line written to it.
func logRefusals(srv *Server) func() passkeyRefusal {
	var logs bytes.Buffer
	srv.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	return func() passkeyRefusal {
		var line passkeyRefusal
		for l := range strings.Lines(logs.String()) {
			if strings.Contains(l, "passkey verification failed") {
				_ = json.Unmarshal([]byte(l), &line)
			}
		}
		return line
	}
}

// wrongOrigin is p's authenticator answering from a page the hostname does
// not list.
func (p *passkeyLogin) wrongOrigin() *passkeytest.Authenticator {
	other := *p.signer
	other.Origin = "https://elsewhere.example.com"
	return &other
}

// A failed passkey sign-in answers with the one body and logs which check
// failed. The origin is checked before the passkey is matched to an
// account, so this one names none, as its audit row does not.
func TestPasskeyLogin_VerificationFailureLogsTheReason(t *testing.T) {
	p := newPasskeyLogin(t, false)
	last := logRefusals(p.srv)

	if w := p.signIn(t, p.wrongOrigin()); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "elsewhere") {
		t.Errorf("sign-in from another origin = %d %s; want 401 naming no reason", w.Code, w.Body.String())
	}
	if line := last(); line.Level != "WARN" || line.Ceremony != "sign-in" || line.User != "" ||
		!strings.Contains(line.Reason, loginOrigin) || !strings.Contains(line.Reason, "https://elsewhere.example.com") {
		t.Errorf("log line = %+v; want a warning for a sign-in naming both origins and no account", line)
	}
}
