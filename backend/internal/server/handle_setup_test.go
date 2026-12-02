package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	"github.com/kubecenter/kubecenter/internal/config"
)

// validSetupBody is a minimal valid setup payload used across the loopback gate tests.
const validSetupBody = `{"username":"admin","password":"password1234"}`

// setupRequest builds a POST /api/v1/setup/init request with the given remote addr and body.
func setupRequest(remoteAddr, body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/setup/init", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remoteAddr
	return req
}

// TestSetupLoopbackDevGate exercises the P1-1 loopback+dev gate for the case
// where Config.Auth.SetupToken is empty. The gate requires BOTH loopback peer
// AND Dev=true; either condition alone is insufficient.
func TestSetupLoopbackDevGate(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		dev        bool
		wantCode   int
	}{
		{
			// Non-loopback peer, Dev=false → 403 (no carve-out applies).
			name:       "non-loopback non-dev → 403",
			remoteAddr: "192.168.1.50:5432",
			dev:        false,
			wantCode:   http.StatusForbidden,
		},
		{
			// Non-loopback peer, Dev=true → 403 (Dev alone is not enough).
			name:       "non-loopback dev → 403",
			remoteAddr: "192.168.1.50:5432",
			dev:        true,
			wantCode:   http.StatusForbidden,
		},
		{
			// Loopback peer, Dev=false (production) → 403 (loopback alone is not enough).
			name:       "loopback non-dev → 403",
			remoteAddr: "127.0.0.1:54321",
			dev:        false,
			wantCode:   http.StatusForbidden,
		},
		{
			// Loopback peer, Dev=true → 201 (the carve-out for local dev setup).
			name:       "loopback dev → 201",
			remoteAddr: "127.0.0.1:54321",
			dev:        true,
			wantCode:   http.StatusCreated,
		},
		{
			// IPv6 loopback peer, Dev=true → 201.
			name:       "ipv6 loopback dev → 201",
			remoteAddr: "[::1]:54321",
			dev:        true,
			wantCode:   http.StatusCreated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t)
			srv.Config.Dev = tt.dev
			// Ensure no setup token is set so the loopback gate is exercised.
			srv.Config.Auth.SetupToken = ""

			req := setupRequest(tt.remoteAddr, validSetupBody)
			w := httptest.NewRecorder()
			srv.Router.ServeHTTP(w, req)

			if w.Code != tt.wantCode {
				t.Errorf("remoteAddr=%q dev=%v: expected %d, got %d: %s",
					tt.remoteAddr, tt.dev, tt.wantCode, w.Code, w.Body.String())
			}
		})
	}
}

// TestSetupConfiguredToken verifies that when a setup token IS configured, the
// constant-time comparison path applies and the loopback gate is bypassed.
func TestSetupConfiguredToken(t *testing.T) {
	tests := []struct {
		name      string
		bodyToken string
		wantCode  int
	}{
		{
			name:      "correct token → 201",
			bodyToken: "my-secret-setup-token",
			wantCode:  http.StatusCreated,
		},
		{
			name:      "wrong token → 403",
			bodyToken: "wrong-token",
			wantCode:  http.StatusForbidden,
		},
		{
			name:      "missing token → 403",
			bodyToken: "",
			wantCode:  http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t)
			srv.Config.Auth.SetupToken = "my-secret-setup-token"

			var bodyStr string
			if tt.bodyToken != "" {
				bodyStr = `{"username":"admin","password":"password1234","setupToken":"` + tt.bodyToken + `"}`
			} else {
				bodyStr = `{"username":"admin","password":"password1234"}`
			}

			// RemoteAddr is non-loopback to confirm the configured-token path
			// does not require a loopback peer.
			req := setupRequest("10.0.0.1:12345", bodyStr)
			w := httptest.NewRecorder()
			srv.Router.ServeHTTP(w, req)

			if w.Code != tt.wantCode {
				t.Errorf("bodyToken=%q: expected %d, got %d: %s",
					tt.bodyToken, tt.wantCode, w.Code, w.Body.String())
			}
		})
	}
}

// TestSetupLoopbackSpoofRejected is the P0 verification test for Finding #1+#8.
//
// It simulates an attacker who has a non-loopback TCP connection but injects
// "X-Forwarded-For: 127.0.0.1" to attempt to pass the loopback gate. The
// full production middleware chain (CaptureSocketPeer → chimw.RealIP → …) is
// exercised by routing through srv.Router.
//
// Expected result: 403 Forbidden, because CaptureSocketPeer stored the true
// TCP peer (203.0.113.10) before chimw.RealIP overwrote r.RemoteAddr, so the
// loopback check reads the ground-truth socket address, not the spoofed header.
func TestSetupLoopbackSpoofRejected(t *testing.T) {
	srv := testServer(t)
	srv.Config.Dev = true           // dev=true so the only gate is the loopback check
	srv.Config.Auth.SetupToken = "" // no token → loopback gate path

	// Build a request whose TCP peer is a public IP, but whose
	// X-Forwarded-For header claims loopback.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/setup/init", strings.NewReader(validSetupBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "127.0.0.1") // attacker-controlled header
	req.RemoteAddr = "203.0.113.10:54321"          // real non-loopback TCP peer (TEST-NET-3)

	w := httptest.NewRecorder()
	// Route through the full chi middleware chain so CaptureSocketPeer and
	// chimw.RealIP both execute in their registered order.
	srv.Router.ServeHTTP(w, req)

	// chi's RealIP will have overwritten r.RemoteAddr to "127.0.0.1" by the
	// time handleSetupInit runs, but CaptureSocketPeer already stored
	// "203.0.113.10:54321" in the context. The loopback gate MUST reject.
	if w.Code != http.StatusForbidden {
		t.Fatalf("loopback spoof via X-Forwarded-For must be rejected with 403 Forbidden, got %d: %s",
			w.Code, w.Body.String())
	}
}

// setupTokenValue is the setup token passkeySetup's server requires.
const setupTokenValue = "setup-secret"

// passkeySetup is a server with passkeys configured, a setup token, and no
// accounts yet.
type passkeySetup struct {
	srv    *Server
	audit  *recordingAuditLogger
	signer *passkeytest.Authenticator
}

func newPasskeySetup(t *testing.T) *passkeySetup {
	t.Helper()
	base := testServer(t)
	users := auth.NewMemoryUserStore()
	store := passkeytest.NewStore(users)
	local := auth.NewLocalProvider(store.Users(), base.Logger)
	registry := auth.NewProviderRegistry()
	registry.RegisterCredential("local", "Local Accounts", local)
	svc, err := passkey.New(passkey.Config{RPID: loginRPID, Origins: []string{loginOrigin}, DisplayName: "k8sCenter"}, store, users)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingAuditLogger{}
	base.Config.Auth.SetupToken = setupTokenValue
	base.Config.Auth.Passkeys = config.PasskeysConfig{RPID: loginRPID, Origins: []string{loginOrigin}}
	srv := New(Deps{
		Config:         base.Config,
		Logger:         base.Logger,
		TokenManager:   base.TokenManager,
		TokenValidator: auth.NewTokenValidator(base.TokenManager, store),
		LocalAuth:      local,
		AuthRegistry:   registry,
		OIDCStateStore: base.OIDCStateStore,
		Sessions:       base.Sessions,
		AuditLogger:    rec,
		RateLimiter:    base.RateLimiter,
		Passkeys:       svc,
		ReadyFn:        func() bool { return true },
	})
	return &passkeySetup{srv: srv, audit: rec, signer: passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)}
}

// post posts body to /auth/passkey/setup/<path> the way the browser does.
func (p *passkeySetup) post(t *testing.T, path string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return (&passkeyLogin{srv: p.srv}).post("/setup/"+path, passkeytest.MustJSON(t, body), nil)
}

// begin begins a setup registration for username with the setup token.
func (p *passkeySetup) begin(t *testing.T, username string) (string, *protocol.CredentialCreation) {
	t.Helper()
	w := p.post(t, "begin", map[string]any{"username": username, "setupToken": setupTokenValue})
	var resp struct {
		Data struct {
			CeremonyID string                      `json:"ceremonyId"`
			Options    protocol.CredentialCreation `json:"options"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Data.CeremonyID == "" {
		t.Fatalf("setup begin: %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
	handle, err := base64.RawURLEncoding.DecodeString(fmt.Sprint(resp.Data.Options.Response.User.ID))
	if err != nil {
		t.Fatal(err)
	}
	resp.Data.Options.Response.User.ID = protocol.URLEncodedBase64(handle)
	return resp.Data.CeremonyID, &resp.Data.Options
}

// finish finishes a setup registration as username with the setup token.
func (p *passkeySetup) finish(t *testing.T, username, ceremonyID string, credential []byte, name string) *httptest.ResponseRecorder {
	t.Helper()
	return p.post(t, "finish", map[string]any{
		"username": username, "setupToken": setupTokenValue,
		"ceremonyId": ceremonyID, "credential": json.RawMessage(credential), "name": name,
	})
}

func (p *passkeySetup) accounts(t *testing.T) int {
	t.Helper()
	n, err := p.srv.LocalAuth.Store().Count(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// setupAudits returns the setup entries with result.
func (p *passkeySetup) setupAudits(result audit.Result) []audit.Entry {
	var out []audit.Entry
	for _, e := range p.audit.snapshot() {
		if e.Action == audit.ActionSetup && e.Result == result {
			out = append(out, e)
		}
	}
	return out
}

// Covers R13, KTD19 and F1's setup steps: with the setup token, the first
// admin registers a passkey; setup creates them only then, with no password,
// signs them in, and they can sign in again with that passkey. Setup is
// then over.
func TestSetupPasskey_CreatesAdminAndSignsIn(t *testing.T) {
	p := newPasskeySetup(t)
	ctx := context.Background()
	id, creation := p.begin(t, "root")
	if creation.Response.User.Name != "root" {
		t.Errorf("the passkey is registered under %q; want root", creation.Response.User.Name)
	}
	if n := p.accounts(t); n != 0 {
		t.Fatalf("begin created %d accounts; want none", n)
	}

	w := p.finish(t, "root", id, p.signer.Create(t, creation), "Laptop")
	var resp struct {
		Data sessionTokens `json:"data"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Data.AccessToken == "" ||
		resp.Data.ExpiresIn != int(auth.AccessTokenLifetime.Seconds()) {
		t.Fatalf("setup finish = %d %s; want 201 with tokens", w.Code, w.Body.String())
	}
	if refreshCookie(w) == "" {
		t.Error("setup set no refresh cookie")
	}
	if code := get(t, p.srv, "/api/v1/auth/stepup", resp.Data.AccessToken); code != http.StatusOK {
		t.Errorf("the setup session = %d; want 200", code)
	}
	rec, err := p.srv.LocalAuth.Store().GetByUsername(ctx, "root")
	if err != nil || rec.PasswordPHC != nil || len(rec.Roles) != 1 || rec.Roles[0] != "admin" {
		t.Fatalf("admin = %+v, %v; want root, an admin with no password", rec, err)
	}
	if list, _ := p.srv.Passkeys.Passkeys(ctx, rec.ID); len(list) != 1 || list[0].Name != "Laptop" {
		t.Errorf("passkeys = %+v; want Laptop", list)
	}
	if got := p.setupAudits(audit.ResultSuccess); len(got) != 1 || got[0].User != "root" || !strings.Contains(got[0].Detail, "no password") {
		t.Errorf("setup audit = %+v; want one success for root noting no password", got)
	}

	if w := (&passkeyLogin{srv: p.srv}).signIn(t, p.signer); w.Code != http.StatusOK {
		t.Errorf("passkey sign-in after setup = %d %s", w.Code, w.Body.String())
	}
	if w := p.post(t, "begin", map[string]any{"username": "other", "setupToken": setupTokenValue}); w.Code != http.StatusGone {
		t.Errorf("begin after setup = %d %s; want 410", w.Code, w.Body.String())
	}
}

// The setup gate guards both steps: without the setup token nothing begins
// and nothing is created. A bad username is refused first.
func TestSetupPasskey_Gate(t *testing.T) {
	p := newPasskeySetup(t)
	for name, body := range map[string]map[string]any{
		"begin without the token":  {"username": "root"},
		"begin with a wrong token": {"username": "root", "setupToken": "wrong"},
	} {
		if w := p.post(t, "begin", body); w.Code != http.StatusForbidden {
			t.Errorf("%s = %d %s; want 403", name, w.Code, w.Body.String())
		}
	}
	if w := p.post(t, "begin", map[string]any{"username": "-root", "setupToken": setupTokenValue}); w.Code != http.StatusBadRequest {
		t.Errorf("begin with a bad username = %d; want 400", w.Code)
	}

	id, creation := p.begin(t, "admin")
	w := p.post(t, "finish", map[string]any{
		"username": "admin", "setupToken": "wrong",
		"ceremonyId": id, "credential": json.RawMessage(p.signer.Create(t, creation)), "name": "Laptop",
	})
	if w.Code != http.StatusForbidden {
		t.Errorf("finish with a wrong token = %d %s; want 403", w.Code, w.Body.String())
	}
	if n := p.accounts(t); n != 0 {
		t.Errorf("accounts = %d; want none", n)
	}
	if got := p.setupAudits(audit.ResultFailure); len(got) != 3 {
		t.Errorf("refused setup audits = %d; want 3 (both bad tokens and the refused finish)", len(got))
	}
}

// A finish that does not complete creates no account: a username other
// than the one begun, a passkey that does not verify, a bad name, a
// missing ceremony id, or an account created in between (410).
func TestSetupPasskey_Refusals(t *testing.T) {
	p := newPasskeySetup(t)

	id, creation := p.begin(t, "root")
	if w := p.finish(t, "admin", id, p.signer.Create(t, creation), "Laptop"); w.Code != http.StatusBadRequest {
		t.Errorf("finish as another username = %d %s; want 400", w.Code, w.Body.String())
	}
	if got := p.setupAudits(audit.ResultFailure); len(got) != 1 || got[0].Detail != "passkey registration failed" {
		t.Errorf("refused setup audits = %+v; want the failed registration", got)
	}

	p.signer.Origin = "https://evil.example"
	id, creation = p.begin(t, "root")
	forged := p.signer.Create(t, creation)
	p.signer.Origin = loginOrigin
	if w := p.finish(t, "root", id, forged, "Laptop"); w.Code != http.StatusBadRequest {
		t.Errorf("a passkey from another origin = %d; want 400", w.Code)
	}

	id, creation = p.begin(t, "ops")
	response := p.signer.Create(t, creation)
	if w := p.finish(t, "ops", id, response, " "); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), auth.ErrPasskeyNameInvalid.Error()) {
		t.Errorf("a blank name = %d %s; want 400 naming the rule", w.Code, w.Body.String())
	}
	if w := p.finish(t, "ops", "", response, "Laptop"); w.Code != http.StatusBadRequest {
		t.Errorf("no ceremony id = %d; want 400", w.Code)
	}
	if n := p.accounts(t); n != 0 {
		t.Fatalf("accounts = %d after refused finishes; want none", n)
	}

	// Someone completes password setup between begin and finish.
	w := httptest.NewRecorder()
	p.srv.Router.ServeHTTP(w, setupRequest("10.0.0.1:1234",
		`{"username":"first","password":"password1234","setupToken":"`+setupTokenValue+`"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("password setup = %d %s", w.Code, w.Body.String())
	}
	if w := p.finish(t, "ops", id, response, "Laptop"); w.Code != http.StatusGone {
		t.Errorf("finish after setup = %d %s; want 410", w.Code, w.Body.String())
	}
	if n := p.accounts(t); n != 1 {
		t.Errorf("accounts = %d; want only the password admin", n)
	}
	// Only the two passkeys that did not verify are audited as failed
	// setups; a bad name or a malformed request is not.
	if got := p.setupAudits(audit.ResultFailure); len(got) != 2 {
		t.Errorf("refused setup audits = %d; want 2", len(got))
	}
}

// Both steps count against the per-account setup throttle, whatever the
// username's case.
func TestSetupPasskey_Throttle(t *testing.T) {
	p := newPasskeySetup(t)
	for range 5 {
		p.begin(t, "root")
	}
	if w := p.post(t, "begin", map[string]any{"username": "ROOT", "setupToken": setupTokenValue}); w.Code != http.StatusTooManyRequests {
		t.Errorf("sixth begin for root = %d; want 429", w.Code)
	}
	if w := p.finish(t, "Root", "x", []byte(`{}`), "Laptop"); w.Code != http.StatusTooManyRequests {
		t.Errorf("finish for root = %d; want 429", w.Code)
	}
}
