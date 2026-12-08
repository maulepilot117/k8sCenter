package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	"github.com/kubecenter/kubecenter/internal/notifications"
	"github.com/kubecenter/kubecenter/internal/store"
)

// fixedPasskeyList is a passkey store whose accounts all hold creds.
type fixedPasskeyList struct {
	*passkeytest.Store
	creds []auth.PasskeyCredential
}

func (f fixedPasskeyList) ListPasskeys(context.Context, string) ([]auth.PasskeyCredential, error) {
	return f.creds, nil
}

// passkeyServiceOver builds a passkey service over a store double.
func passkeyServiceOver[S interface {
	auth.PasskeyStore
	auth.EnrollmentLinkStore
	auth.SessionEpochSource
}](t *testing.T, store S) *passkey.Service {
	t.Helper()
	svc, err := passkey.New(passkey.Config{RPID: loginRPID, Origins: []string{loginOrigin}, DisplayName: "k8sCenter"},
		store, auth.NewMemoryUserStore())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// emptyStore is the in-memory store a double wraps.
func emptyStore() *passkeytest.Store { return passkeytest.NewStore(auth.NewMemoryUserStore()) }

// passkeysBoundTo is a passkey service over store whose hostname in force
// is rpID with origins. An empty rpID is an install where no admin has
// saved a hostname yet, so passkeys are not set up.
func passkeysBoundTo(rpID string, origins []string, store *passkeytest.Store) *passkey.Service {
	preset := passkey.Config{RPID: rpID, Origins: origins, DisplayName: "k8sCenter"}
	return passkey.NewWithHostnames(passkey.NewHostnames(preset, nil), store, store.Users())
}

// passkeysUnreadable is a passkey service whose saved hostname cannot be
// read (the settings database is down), so no one can tell whether
// passkeys are set up.
func passkeysUnreadable(store *passkeytest.Store) *passkey.Service {
	hosts := passkey.NewHostnames(passkey.Config{DisplayName: "k8sCenter"}, unreadableHostname{})
	return passkey.NewWithHostnames(hosts, store, store.Users())
}

type unreadableHostname struct{}

func (unreadableHostname) PasskeyHostname(context.Context) (store.PasskeyHostname, error) {
	return store.PasskeyHostname{}, errors.New("database down")
}

func (unreadableHostname) SetPasskeyHostname(context.Context, store.PasskeyHostname) error {
	return errors.New("database down")
}

func listMyPasskeys(srv *Server, token string) *httptest.ResponseRecorder {
	return serve(srv, authedRequest(http.MethodGet, "/api/v1/auth/me/passkeys", token, ""))
}

type passkeyList struct {
	Data     []passkeySummary `json:"data"`
	Metadata struct {
		Total int `json:"total"`
	} `json:"metadata"`
}

func decodePasskeyList(t *testing.T, w *httptest.ResponseRecorder) passkeyList {
	t.Helper()
	var out passkeyList
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("list = %d %s; want 200", w.Code, w.Body.String())
	}
	return out
}

// Covers R8/R34: each passkey shows its name, provider (from the server's
// live names, falling back to the snapshot), synced or device-bound, when it
// was added and last used, and nothing secret.
func TestListMyPasskeys_Fields(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)

	google := []byte{0xea, 0x9b, 0x8d, 0x66, 0x4d, 0x01, 0x1d, 0x21, 0x3c, 0xe4, 0xb6, 0xb4, 0x8c, 0xb5, 0x75, 0xd4}
	fresh := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01}
	p.srv.ProviderNames.Replace(1, map[string]string{"11223344-5566-7788-99aa-bbccddeeff01": "Fresh Vault"})

	added := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	used := time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC)
	creds := []auth.PasskeyCredential{
		{ID: "pk-1", UserID: p.userID, Name: "Phone", AAGUID: google, BackupEligible: true, BackupState: true,
			CredentialID: []byte("credential-id-one-0123"), PublicKey: []byte("public-key-bytes-one"), CreatedAt: added, LastUsedAt: &used},
		{ID: "pk-2", UserID: p.userID, Name: "Desk key", AAGUID: make([]byte, 16), CreatedAt: added.Add(time.Hour)},
		{ID: "pk-3", UserID: p.userID, Name: "New vault", AAGUID: fresh, BackupEligible: true, CreatedAt: added.Add(2 * time.Hour)},
	}
	p.srv.Passkeys = passkeyServiceOver(t, fixedPasskeyList{emptyStore(), creds})

	w := listMyPasskeys(p.srv, token)
	got := decodePasskeyList(t, w)
	want := []passkeySummary{
		{ID: "pk-1", Name: "Phone", Provider: "Google Password Manager", Synced: true, CreatedAt: added, LastUsedAt: &used},
		{ID: "pk-2", Name: "Desk key", Provider: passkey.UnknownProvider, Synced: false, CreatedAt: added.Add(time.Hour)},
		{ID: "pk-3", Name: "New vault", Provider: "Fresh Vault", Synced: true, CreatedAt: added.Add(2 * time.Hour)},
	}
	if len(got.Data) != len(want) || got.Metadata.Total != len(want) {
		t.Fatalf("got %d passkeys (total %d); want %d", len(got.Data), got.Metadata.Total, len(want))
	}
	for i := range want {
		g, wnt := got.Data[i], want[i]
		if g.ID != wnt.ID || g.Name != wnt.Name || g.Provider != wnt.Provider || g.Synced != wnt.Synced ||
			!g.CreatedAt.Equal(wnt.CreatedAt) || (g.LastUsedAt == nil) != (wnt.LastUsedAt == nil) ||
			(g.LastUsedAt != nil && !g.LastUsedAt.Equal(*wnt.LastUsedAt)) {
			t.Errorf("passkey %d = %+v; want %+v", i, g, wnt)
		}
	}
	if !strings.Contains(w.Body.String(), `"lastUsedAt":null`) {
		t.Error("a never-used passkey does not report lastUsedAt as null")
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
	body := w.Body.String()
	for _, secret := range [][]byte{creds[0].CredentialID, creds[0].PublicKey} {
		for _, enc := range []string{base64.StdEncoding.EncodeToString(secret), base64.RawURLEncoding.EncodeToString(secret)} {
			if strings.Contains(body, enc) {
				t.Errorf("the list carries key material (%s)", enc)
			}
		}
	}
}

// Without passkeys configured, and for an account that is not local, the
// list is empty, and the store is not read for a non-local account.
func TestListMyPasskeys_Empty(t *testing.T) {
	plain := testServer(t)
	token, _ := loginAdmin(t, plain)
	if got := decodePasskeyList(t, listMyPasskeys(plain, token)); len(got.Data) != 0 || got.Metadata.Total != 0 {
		t.Errorf("without passkeys configured: %+v; want an empty list", got)
	}
	if body := listMyPasskeys(plain, token).Body.String(); !strings.Contains(body, `"data":[]`) {
		t.Errorf("body = %s; want data as an empty array, not omitted", body)
	}

	p := newPasskeyLogin(t, false)
	p.srv.Passkeys = passkeyServiceOver(t, failingPasskeyList{emptyStore()})
	sid, err := auth.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	oidc, err := p.srv.TokenManager.IssueAccessToken(&auth.User{
		ID: "oidc:idp:" + p.userID, Username: "carol", Provider: "oidc", Roles: []string{"viewer"}, SessionID: sid,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodePasskeyList(t, listMyPasskeys(p.srv, oidc)); len(got.Data) != 0 {
		t.Errorf("OIDC account: %+v; want an empty list", got)
	}
}

// A store that cannot be read answers 503, and the route needs a signed-in
// caller.
func TestListMyPasskeys_UnreadableAndUnauthenticated(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)
	p.srv.Passkeys = passkeyServiceOver(t, failingPasskeyList{emptyStore()})
	if w := listMyPasskeys(p.srv, token); w.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable store = %d %s; want 503", w.Code, w.Body.String())
	}
	w := serve(p.srv, httptest.NewRequest(http.MethodGet, "/api/v1/auth/me/passkeys", nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no token = %d; want 401", w.Code)
	}
}

// passkeyEnroll is a server with passkeys configured whose session epochs
// and password rules come from the passkey store, as in production, with
// two local accounts on passwords: admin (password1234, the caller signIn
// uses) and bob (password5678).
type passkeyEnroll struct {
	srv     *Server
	store   *passkeytest.Store
	audit   *recordingAuditLogger
	alerts  *alertRecorder
	adminID string
	bobID   string
}

func newPasskeyEnroll(t *testing.T) *passkeyEnroll {
	t.Helper()
	ctx := context.Background()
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
	alerts := &alertRecorder{}
	srv.SecurityAlerts = alerts
	admin, err := local.CreateUser(ctx, "admin", "password1234", []string{"admin"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	bob, err := local.CreateUser(ctx, "bob", "password5678", []string{"viewer"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &passkeyEnroll{srv: srv, store: store, audit: rec, alerts: alerts, adminID: admin.ID, bobID: bob.ID}
}

// loginAddr numbers passwordLogin's client addresses.
var loginAddr int

// passwordLogin posts a password sign-in. Each call comes from its own
// client address, so the sign-in limiter's count from signIn and refresh,
// which share httptest's default one, does not refuse it.
func passwordLogin(srv *Server, username, password string) *httptest.ResponseRecorder {
	loginAddr++
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	req.RemoteAddr = fmt.Sprintf("203.0.113.%d:4000", loginAddr%250+1)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	return serve(srv, req)
}

// signInAs signs username in with a password and opens a step-up window
// for the new session.
func signInAs(t *testing.T, srv *Server, username, password string) string {
	t.Helper()
	w := passwordLogin(srv, username, password)
	var resp struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("sign-in as %s: %d %s", username, w.Code, w.Body.String())
	}
	grantStepUp(t, srv, resp.Data.AccessToken)
	return resp.Data.AccessToken
}

func (e *passkeyEnroll) begin(t *testing.T, token string) (string, *protocol.CredentialCreation) {
	t.Helper()
	w := serve(e.srv, authedRequest(http.MethodPost, "/api/v1/auth/me/passkeys/begin", token, ""))
	var resp struct {
		Data struct {
			CeremonyID string                      `json:"ceremonyId"`
			Options    protocol.CredentialCreation `json:"options"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Data.CeremonyID == "" {
		t.Fatalf("begin: %d %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("begin Cache-Control = %q; want no-store", got)
	}
	// The user handle arrives as base64url text, as a browser receives it.
	handle, err := base64.RawURLEncoding.DecodeString(fmt.Sprint(resp.Data.Options.Response.User.ID))
	if err != nil {
		t.Fatalf("user handle %v: %v", resp.Data.Options.Response.User.ID, err)
	}
	resp.Data.Options.Response.User.ID = protocol.URLEncodedBase64(handle)
	return resp.Data.CeremonyID, &resp.Data.Options
}

func (e *passkeyEnroll) finish(t *testing.T, token, ceremonyID string, credential []byte, name string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	body := passkeytest.MustJSON(t, map[string]any{
		"ceremonyId": ceremonyID, "credential": json.RawMessage(credential), "name": name,
	})
	req := authedRequest(http.MethodPost, "/api/v1/auth/me/passkeys/finish", token, string(body))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return serve(e.srv, req)
}

// add registers signer's passkey on token's account.
func (e *passkeyEnroll) add(t *testing.T, token string, signer *passkeytest.Authenticator, name string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	id, creation := e.begin(t, token)
	return e.finish(t, token, id, signer.Create(t, creation), name, cookies...)
}

func decodeAdded(t *testing.T, w *httptest.ResponseRecorder) passkeyAdded {
	t.Helper()
	var resp struct {
		Data passkeyAdded `json:"data"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("add = %d %s; want 201", w.Code, w.Body.String())
	}
	return resp.Data
}

func refreshCookie(w *httptest.ResponseRecorder) string {
	for _, c := range w.Result().Cookies() {
		if c.Name == "refresh_token" {
			return c.Value
		}
	}
	return ""
}

// passkeyAudits returns the passkey_add entries.
func (e *passkeyEnroll) passkeyAudits() []audit.Entry {
	var out []audit.Entry
	for _, entry := range e.audit.snapshot() {
		if entry.Action == audit.ActionPasskeyAdd {
			out = append(out, entry)
		}
	}
	return out
}

func (e *passkeyEnroll) count(t *testing.T, userID string) int {
	t.Helper()
	list, err := e.srv.Passkeys.Passkeys(context.Background(), userID)
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

// Covers R23: adding a passkey needs a step-up window, at begin and at
// finish.
func TestAddPasskey_NeedsStepUp(t *testing.T) {
	e := newPasskeyEnroll(t)
	token, _ := signIn(t, e.srv)
	for _, path := range []string{"/api/v1/auth/me/passkeys/begin", "/api/v1/auth/me/passkeys/finish"} {
		assertStepUpRequired(t, serve(e.srv, authedRequest(http.MethodPost, path, token, `{}`)), auth.StepUpMethodPassword)
	}
	if n := e.count(t, e.adminID); n != 0 {
		t.Errorf("passkeys after refused requests = %d; want 0", n)
	}
}

// A passkey that fails verification is answered with the one message, and
// the server log says which check failed and for whom: here, a page served
// from an origin the hostname does not list.
func TestAddPasskey_VerificationFailureLogsTheReason(t *testing.T) {
	e := newPasskeyEnroll(t)
	var logs bytes.Buffer
	e.srv.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	token, _ := signIn(t, e.srv)
	grantStepUp(t, e.srv, token)

	w := e.add(t, token, passkeytest.NewAuthenticator(t, loginRPID, "https://elsewhere.example.com"), "Laptop")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "the passkey could not be verified") || strings.Contains(w.Body.String(), "elsewhere") {
		t.Errorf("add from another origin = %d %s; want 400 naming no reason", w.Code, w.Body.String())
	}
	var line struct {
		Level, Msg, Ceremony, User, Reason string
	}
	for l := range strings.Lines(logs.String()) {
		if strings.Contains(l, "passkey verification failed") {
			_ = json.Unmarshal([]byte(l), &line)
		}
	}
	if line.Level != "WARN" || line.Ceremony != "registration" || line.User != "admin" ||
		!strings.Contains(line.Reason, loginOrigin) || !strings.Contains(line.Reason, "https://elsewhere.example.com") {
		t.Errorf("log line = %+v; want a warning for admin's registration naming both origins\n%s", line, logs.String())
	}
}

// Covers F3 and KTD4/KTD6: the first passkey turns the password off and ends
// every older session, the caller's old tokens included; the caller carries
// on in the same sign-in session, step-up window and all, on new tokens. The
// owner gets both alerts and the add is audited.
func TestAddPasskey_FirstRetiresPassword(t *testing.T) {
	e := newPasskeyEnroll(t)
	other, otherRT := signIn(t, e.srv)
	token, rt := signIn(t, e.srv)
	grantStepUp(t, e.srv, token)

	w := e.add(t, token, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Laptop",
		&http.Cookie{Name: "refresh_token", Value: rt})
	added := decodeAdded(t, w)
	if added.Passkey.ID == "" || added.Passkey.Name != "Laptop" || !added.Passkey.Synced {
		t.Errorf("passkey = %+v; want the synced Laptop with its id", added.Passkey)
	}
	if added.AccessToken == "" || added.ExpiresIn != int(auth.AccessTokenLifetime.Seconds()) {
		t.Fatalf("access token %q expiring in %d; want a new token for the caller", added.AccessToken, added.ExpiresIn)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
	newRT := refreshCookie(w)
	if newRT == "" || newRT == rt {
		t.Fatalf("refresh cookie %q; want a new one", newRT)
	}

	oldClaims, err := e.srv.TokenManager.ValidateAccessToken(token)
	if err != nil {
		t.Fatal(err)
	}
	newClaims, err := e.srv.TokenManager.ValidateAccessToken(added.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if newClaims.SessionID != oldClaims.SessionID || newClaims.SessionEpoch != oldClaims.SessionEpoch+1 {
		t.Errorf("new token session %q epoch %d; want session %q at epoch %d",
			newClaims.SessionID, newClaims.SessionEpoch, oldClaims.SessionID, oldClaims.SessionEpoch+1)
	}
	if _, ok := activeGrant(t, e.srv, added.AccessToken); !ok {
		t.Error("the caller's step-up window ended")
	}

	if code := get(t, e.srv, "/api/v1/auth/stepup", added.AccessToken); code != http.StatusOK {
		t.Errorf("/auth/stepup with the new token = %d; want 200", code)
	}
	for name, tok := range map[string]string{"the caller's old": token, "another session's": other} {
		if code := get(t, e.srv, "/api/v1/auth/stepup", tok); code != http.StatusUnauthorized {
			t.Errorf("/auth/stepup with %s token = %d; want 401", name, code)
		}
	}
	for name, tok := range map[string]string{"the caller's old": rt, "another session's": otherRT} {
		if code, _, _ := refresh(t, e.srv, tok); code != http.StatusUnauthorized {
			t.Errorf("refresh with %s refresh token = %d; want 401", name, code)
		}
	}
	if code, _, _ := refresh(t, e.srv, newRT); code != http.StatusOK {
		t.Errorf("refresh with the new refresh token = %d; want 200", code)
	}
	if w := passwordLogin(e.srv, "admin", "password1234"); w.Code != http.StatusUnauthorized {
		t.Errorf("password sign-in after the first passkey = %d; want 401", w.Code)
	}

	alerts := e.alerts.snapshot()
	if len(alerts) != 2 ||
		alerts[0] != (recordedAlert{e.adminID, notifications.SecurityPasskeyAdded, "Laptop", nil}) ||
		alerts[1] != (recordedAlert{e.adminID, notifications.SecurityPasswordRemoved, "", nil}) {
		t.Errorf("alerts = %+v; want passkey_added naming Laptop, then password_removed", alerts)
	}
	audits := e.passkeyAudits()
	if len(audits) != 1 || audits[0].Result != audit.ResultSuccess || audits[0].User != "admin" ||
		audits[0].ResourceName != added.Passkey.ID || audits[0].Detail != "passkey: Laptop; password sign-in turned off" {
		t.Errorf("passkey_add audits = %+v; want one success naming the passkey and the password change", audits)
	}
}

// A later passkey changes nothing else: no new tokens, every session keeps
// going, and only the passkey_added alert is sent.
func TestAddPasskey_LaterPasskeyKeepsSessions(t *testing.T) {
	e := newPasskeyEnroll(t)
	token, _ := signIn(t, e.srv)
	grantStepUp(t, e.srv, token)
	laptop := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
	token = decodeAdded(t, e.add(t, token, laptop, "Laptop")).AccessToken
	other := passkeyAccessToken(t, &passkeyLogin{srv: e.srv, signer: laptop})

	w := e.add(t, token, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone")
	added := decodeAdded(t, w)
	if added.AccessToken != "" || strings.Contains(w.Body.String(), "accessToken") || refreshCookie(w) != "" {
		t.Errorf("a later passkey issued tokens: %s", w.Body.String())
	}
	for name, tok := range map[string]string{"the caller's": token, "another session's": other} {
		if code := get(t, e.srv, "/api/v1/auth/stepup", tok); code != http.StatusOK {
			t.Errorf("/auth/stepup with %s token = %d; want 200", name, code)
		}
	}
	if n := e.count(t, e.adminID); n != 2 {
		t.Errorf("passkeys = %d; want 2", n)
	}
	alerts := e.alerts.snapshot()
	if len(alerts) != 3 || alerts[2] != (recordedAlert{e.adminID, notifications.SecurityPasskeyAdded, "Phone", nil}) {
		t.Errorf("alerts = %+v; want one passkey_added naming Phone after the first passkey's two", alerts)
	}
	if audits := e.passkeyAudits(); len(audits) != 2 || audits[1].Detail != "passkey: Phone" {
		t.Errorf("passkey_add audits = %+v; want the second naming Phone only", audits)
	}
}

// A registration still in flight when an admin revokes every passkey of the
// account cannot outlive the revoke. The revoke here goes straight to the
// store, as one on another replica would, so this process's epoch cache
// still lets the request through; the store's epoch fence refuses it, no
// passkey is stored, no session is minted and the refusal is audited.
func TestAddPasskey_RevokedWhileInFlight(t *testing.T) {
	e := newPasskeyEnroll(t)
	bob := signInAs(t, e.srv, "bob", "password5678")
	grantStepUp(t, e.srv, bob)
	bob = decodeAdded(t, e.add(t, bob, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Laptop")).AccessToken

	ceremony, creation := e.begin(t, bob)
	if _, err := e.store.RevokePasskeys(context.Background(), auth.PasskeyRevocation{UserID: e.bobID}); err != nil {
		t.Fatal(err)
	}
	w := e.finish(t, bob, ceremony, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin).Create(t, creation), "Phone")
	if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "accessToken") || refreshCookie(w) != "" {
		t.Fatalf("finish after the revoke = %d %s; want 401 with no tokens", w.Code, w.Body.String())
	}
	if n := e.count(t, e.bobID); n != 0 {
		t.Errorf("passkeys after the refused add = %d; want 0", n)
	}
	audits := e.passkeyAudits()
	if last := audits[len(audits)-1]; last.Result != audit.ResultFailure || last.Detail != "session ended before the passkey was stored" {
		t.Errorf("last passkey_add audit = %+v; want the refusal", last)
	}
}

// A ceremony begun by one account cannot add a passkey to another: the
// finish is refused and audited, nothing is stored on either account, and
// the ceremony is spent.
func TestAddPasskey_CeremonyBoundToCaller(t *testing.T) {
	e := newPasskeyEnroll(t)
	admin := signInAs(t, e.srv, "admin", "password1234")
	bob := signInAs(t, e.srv, "bob", "password5678")
	signer := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)

	bobsCeremony, creation := e.begin(t, bob)
	w := e.finish(t, admin, bobsCeremony, signer.Create(t, creation), "Stolen")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("finishing bob's ceremony as admin = %d %s; want 400", w.Code, w.Body.String())
	}
	if w := e.finish(t, bob, bobsCeremony, signer.Create(t, creation), "Bob's"); w.Code != http.StatusBadRequest {
		t.Errorf("bob finishing his spent ceremony = %d; want 400", w.Code)
	}
	for _, id := range []string{e.adminID, e.bobID} {
		if n := e.count(t, id); n != 0 {
			t.Errorf("account %s holds %d passkeys; want 0", id, n)
		}
	}
	if audits := e.passkeyAudits(); len(audits) == 0 || audits[0].Result != audit.ResultFailure ||
		audits[0].User != "admin" || audits[0].Detail != "passkey registration failed" {
		t.Errorf("passkey_add audits = %+v; want admin's failure first", audits)
	}
	if alerts := e.alerts.snapshot(); len(alerts) != 0 {
		t.Errorf("alerts = %+v; want none", alerts)
	}
	if w := passwordLogin(e.srv, "bob", "password5678"); w.Code != http.StatusOK {
		t.Errorf("bob's password sign-in = %d; want 200", w.Code)
	}
}

// Requests that cannot add a passkey are refused with the reason, and a bad
// name does not spend the ceremony.
func TestAddPasskey_Refusals(t *testing.T) {
	e := newPasskeyEnroll(t)
	token := signInAs(t, e.srv, "admin", "password1234")
	signer := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)

	id, creation := e.begin(t, token)
	response := signer.Create(t, creation)
	if w := e.finish(t, token, id, response, " "); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"message":"`+auth.ErrPasskeyNameInvalid.Error()+`"`) {
		t.Errorf("blank name = %d %s; want 400 naming the rule", w.Code, w.Body.String())
	}
	token = decodeAdded(t, e.finish(t, token, id, response, "Laptop")).AccessToken

	if w := e.add(t, token, signer, "Again"); w.Code != http.StatusConflict {
		t.Errorf("the same passkey again = %d %s; want 409", w.Code, w.Body.String())
	}
	if audits := e.passkeyAudits(); len(audits) != 2 || audits[1].Result != audit.ResultFailure || audits[1].Detail != "passkey already registered" {
		t.Errorf("passkey_add audits = %+v; want the duplicate audited as a failure", audits)
	}
	// A body that is not a finish request is refused before the service
	// sees it, so it is not audited; an unknown ceremony is a failed
	// registration.
	for name, body := range map[string]string{
		"malformed JSON":  `{`,
		"bad ceremony id": `{"ceremonyId":"not a ceremony!","credential":{"id":"x"},"name":"Key"}`,
		"no credential":   `{"ceremonyId":"abc-123","name":"Key"}`,
	} {
		w := serve(e.srv, authedRequest(http.MethodPost, "/api/v1/auth/me/passkeys/finish", token, body))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid request body") {
			t.Errorf("%s = %d %s; want 400 invalid request body", name, w.Code, w.Body.String())
		}
	}
	if audits := e.passkeyAudits(); len(audits) != 2 {
		t.Errorf("malformed bodies were audited: %+v", audits[2:])
	}
	w := serve(e.srv, authedRequest(http.MethodPost, "/api/v1/auth/me/passkeys/finish", token,
		`{"ceremonyId":"abc-123","credential":{"id":"x"},"name":"Key"}`))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "could not be verified") {
		t.Errorf("unknown ceremony = %d %s; want 400", w.Code, w.Body.String())
	}
	if audits := e.passkeyAudits(); len(audits) != 3 || audits[2].Detail != "passkey registration failed" {
		t.Errorf("passkey_add audits = %+v; want the unknown ceremony audited as a failure", audits)
	}
	if n := e.count(t, e.adminID); n != 1 {
		t.Errorf("passkeys = %d; want 1", n)
	}

	// An account that is not local signs in through its identity provider.
	sid, err := auth.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	oidc, err := e.srv.TokenManager.IssueAccessToken(&auth.User{
		ID: "oidc:idp:carol", Username: "carol", Provider: "oidc", Roles: []string{"viewer"}, SessionID: sid,
	})
	if err != nil {
		t.Fatal(err)
	}
	grantStepUp(t, e.srv, oidc)
	for _, path := range []string{"/api/v1/auth/me/passkeys/begin", "/api/v1/auth/me/passkeys/finish"} {
		w := serve(e.srv, authedRequest(http.MethodPost, path, oidc, `{}`))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "local accounts only") {
			t.Errorf("OIDC caller at %s = %d %s; want 400", path, w.Code, w.Body.String())
		}
	}
}

// A store that cannot be read refuses before the ceremony is spent, and an
// alert that cannot be sent does not undo the passkey (KTD20).
func TestAddPasskey_StoreAndAlertFailures(t *testing.T) {
	e := newPasskeyEnroll(t)
	token := signInAs(t, e.srv, "admin", "password1234")
	signer := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
	id, creation := e.begin(t, token)
	response := signer.Create(t, creation)

	working := e.srv.Passkeys
	e.srv.Passkeys = passkeyServiceOver(t, failingPasskeyList{emptyStore()})
	if w := e.finish(t, token, id, response, "Laptop"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable store = %d %s; want 503", w.Code, w.Body.String())
	}
	e.srv.Passkeys = working

	e.alerts.err = errors.New("notification store down")
	added := decodeAdded(t, e.finish(t, token, id, response, "Laptop"))
	if added.AccessToken == "" || e.count(t, e.adminID) != 1 {
		t.Errorf("with alerts failing: %+v, %d passkeys; want the passkey stored and the caller re-signed", added, e.count(t, e.adminID))
	}
}

// enroll signs username in, gives them a first passkey named name, and
// returns the caller's continued access token, the authenticator and the
// passkey's id. The session keeps its step-up window.
func (e *passkeyEnroll) enroll(t *testing.T, username, password, name string) (string, *passkeytest.Authenticator, string) {
	t.Helper()
	token := signInAs(t, e.srv, username, password)
	signer := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
	added := decodeAdded(t, e.add(t, token, signer, name))
	return added.AccessToken, signer, added.Passkey.ID
}

func (e *passkeyEnroll) rename(token, id, body string) *httptest.ResponseRecorder {
	return serve(e.srv, authedRequest(http.MethodPatch, "/api/v1/auth/me/passkeys/"+id, token, body))
}

func (e *passkeyEnroll) remove(token, id string) *httptest.ResponseRecorder {
	return serve(e.srv, authedRequest(http.MethodDelete, "/api/v1/auth/me/passkeys/"+id, token, ""))
}

// auditsOf returns the entries recorded for action.
func (e *passkeyEnroll) auditsOf(action audit.Action) []audit.Entry {
	var out []audit.Entry
	for _, entry := range e.audit.snapshot() {
		if entry.Action == action {
			out = append(out, entry)
		}
	}
	return out
}

// Renaming needs only a sign-in, applies to the caller's own passkeys, and
// is audited.
func TestRenamePasskey(t *testing.T) {
	e := newPasskeyEnroll(t)
	token, _, id := e.enroll(t, "admin", "password1234", "Laptop")
	_, _, bobs := e.enroll(t, "bob", "password5678", "Bob's key")
	if w := serve(e.srv, authedRequest(http.MethodDelete, "/api/v1/auth/stepup", token, "")); w.Code != http.StatusOK && w.Code != http.StatusNoContent {
		t.Fatalf("ending the step-up window = %d %s", w.Code, w.Body.String())
	}

	if w := e.rename(token, id, `{"name":"Work laptop"}`); w.Code != http.StatusNoContent {
		t.Fatalf("rename = %d %s; want 204 without a step-up window", w.Code, w.Body.String())
	}
	if got := decodePasskeyList(t, listMyPasskeys(e.srv, token)); len(got.Data) != 1 || got.Data[0].Name != "Work laptop" {
		t.Errorf("after rename: %+v; want Work laptop", got.Data)
	}
	audits := e.auditsOf(audit.ActionPasskeyRename)
	if len(audits) != 1 || audits[0].Result != audit.ResultSuccess || audits[0].User != "admin" ||
		audits[0].ResourceName != id || audits[0].Detail != "passkey: Work laptop" {
		t.Errorf("passkey_rename audits = %+v; want one naming the passkey", audits)
	}

	for name, tc := range map[string]struct {
		id, body string
		code     int
		message  string
	}{
		"blank name":            {id, `{"name":" "}`, http.StatusBadRequest, auth.ErrPasskeyNameInvalid.Error()},
		"malformed body":        {id, `{`, http.StatusBadRequest, "invalid request body"},
		"another account's key": {bobs, `{"name":"Mine now"}`, http.StatusNotFound, "passkey not found"},
		"unknown id":            {"not-a-passkey", `{"name":"Key"}`, http.StatusNotFound, "passkey not found"},
	} {
		w := e.rename(token, tc.id, tc.body)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), `"message":"`+tc.message+`"`) {
			t.Errorf("%s = %d %s; want %d %q", name, w.Code, w.Body.String(), tc.code, tc.message)
		}
	}
	if n := len(e.auditsOf(audit.ActionPasskeyRename)); n != 1 {
		t.Errorf("refused renames were audited: %d entries", n)
	}
	bobsList, _ := e.srv.Passkeys.Passkeys(context.Background(), e.bobID)
	if len(bobsList) != 1 || bobsList[0].Name != "Bob's key" {
		t.Errorf("bob's passkeys = %+v; want Bob's key unchanged", bobsList)
	}
}

// Covers AE2 and R23: removing needs a step-up window, and the account's
// last passkey cannot be removed.
func TestRemovePasskey_LastRefused(t *testing.T) {
	e := newPasskeyEnroll(t)
	token, _, id := e.enroll(t, "admin", "password1234", "Laptop")

	w := e.remove(token, id)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "last passkey") {
		t.Errorf("removing the last passkey = %d %s; want 409", w.Code, w.Body.String())
	}
	if n := e.count(t, e.adminID); n != 1 {
		t.Errorf("passkeys = %d; want 1", n)
	}
	if code := get(t, e.srv, "/api/v1/auth/stepup", token); code != http.StatusOK {
		t.Errorf("the caller's session after a refused removal = %d; want 200", code)
	}

	serve(e.srv, authedRequest(http.MethodDelete, "/api/v1/auth/stepup", token, ""))
	assertStepUpRequired(t, e.remove(token, id), auth.StepUpMethodPasskey)
	if n := len(e.auditsOf(audit.ActionPasskeyRemove)); n != 0 {
		t.Errorf("refused removals were audited: %d entries", n)
	}
}

// Removing a passkey ends every other session, the ones signed in with it
// included; the caller carries on in the same session on new tokens. The
// removal is audited and the owner is alerted.
func TestRemovePasskey_EndsOtherSessions(t *testing.T) {
	e := newPasskeyEnroll(t)
	token, laptop, laptopID := e.enroll(t, "admin", "password1234", "Laptop")
	phone := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
	phoneID := decodeAdded(t, e.add(t, token, phone, "Phone")).Passkey.ID
	signer := &passkeyLogin{srv: e.srv}
	other := passkeyAccessToken(t, &passkeyLogin{srv: e.srv, signer: phone})
	_, _, bobs := e.enroll(t, "bob", "password5678", "Bob's key")

	for name, id := range map[string]string{"another account's": bobs, "an unknown": "not-a-passkey"} {
		if w := e.remove(token, id); w.Code != http.StatusNotFound {
			t.Errorf("removing %s passkey = %d %s; want 404", name, w.Code, w.Body.String())
		}
	}

	w := e.remove(token, phoneID)
	var resp struct {
		Data passkeyRemoved `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil ||
		resp.Data.AccessToken == "" || resp.Data.ExpiresIn != int(auth.AccessTokenLifetime.Seconds()) {
		t.Fatalf("remove = %d %s; want 200 with new tokens", w.Code, w.Body.String())
	}
	// R9: the browser is told which passkey to stop offering.
	if got, want := resp.Data.CredentialID, base64.RawURLEncoding.EncodeToString(phone.CredID); got != want {
		t.Errorf("credentialId = %q; want the phone's, %q", got, want)
	}
	if refreshCookie(w) == "" {
		t.Error("no new refresh cookie")
	}
	oldClaims, _ := e.srv.TokenManager.ValidateAccessToken(token)
	newClaims, _ := e.srv.TokenManager.ValidateAccessToken(resp.Data.AccessToken)
	if newClaims == nil || oldClaims == nil || newClaims.SessionID != oldClaims.SessionID || newClaims.SessionEpoch != oldClaims.SessionEpoch+1 {
		t.Errorf("new token %+v; want the caller's session at the next epoch", newClaims)
	}
	if _, ok := activeGrant(t, e.srv, resp.Data.AccessToken); !ok {
		t.Error("the caller's step-up window ended")
	}
	if code := get(t, e.srv, "/api/v1/auth/stepup", resp.Data.AccessToken); code != http.StatusOK {
		t.Errorf("/auth/stepup with the new token = %d; want 200", code)
	}
	for name, tok := range map[string]string{"the caller's old": token, "the phone session's": other} {
		if code := get(t, e.srv, "/api/v1/auth/stepup", tok); code != http.StatusUnauthorized {
			t.Errorf("/auth/stepup with %s token = %d; want 401", name, code)
		}
	}
	if w := signer.signIn(t, phone); w.Code != http.StatusUnauthorized {
		t.Errorf("sign-in with the removed passkey = %d; want 401", w.Code)
	}
	if w := signer.signIn(t, laptop); w.Code != http.StatusOK {
		t.Errorf("sign-in with the kept passkey = %d; want 200", w.Code)
	}
	if list, _ := e.srv.Passkeys.Passkeys(context.Background(), e.adminID); len(list) != 1 || list[0].ID != laptopID {
		t.Errorf("passkeys = %+v; want only the laptop", list)
	}

	alerts := e.alerts.snapshot()
	want := recordedAlert{e.adminID, notifications.SecurityPasskeyRemoved, "Phone", nil}
	if alerts[len(alerts)-1] != want || slices.ContainsFunc(alerts[:len(alerts)-1], func(a recordedAlert) bool { return a.event == notifications.SecurityPasskeyRemoved }) {
		t.Errorf("alerts = %+v; want one passkey_removed naming Phone, last", alerts)
	}
	audits := e.auditsOf(audit.ActionPasskeyRemove)
	if len(audits) != 1 || audits[0].Result != audit.ResultSuccess || audits[0].User != "admin" ||
		audits[0].ResourceName != phoneID || audits[0].Detail != "passkey: Phone" {
		t.Errorf("passkey_remove audits = %+v; want one naming Phone", audits)
	}
}

// A session the account has moved past cannot change its passkeys, even
// while this process still holds the session's old epoch from cache (the
// account's sessions were ended on another replica). Both the add and the
// removal are refused with 401, change nothing and issue no tokens.
func TestOwnPasskeyChanges_RefuseEndedSession(t *testing.T) {
	e := newPasskeyEnroll(t)
	token, _, _ := e.enroll(t, "admin", "password1234", "Laptop")
	phoneID := decodeAdded(t, e.add(t, token, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone")).Passkey.ID
	ceremony, creation := e.begin(t, token) // the validator now holds this epoch
	if _, err := e.store.BumpSessionEpoch(context.Background(), e.adminID); err != nil {
		t.Fatal(err)
	}

	added := e.finish(t, token, ceremony, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin).Create(t, creation), "Key")
	removed := e.remove(token, phoneID)
	for name, w := range map[string]*httptest.ResponseRecorder{"add": added, "remove": removed} {
		if w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "accessToken") || refreshCookie(w) != "" {
			t.Errorf("%s from an ended session = %d %s; want 401 with no tokens", name, w.Code, w.Body.String())
		}
	}
	if n := e.count(t, e.adminID); n != 2 {
		t.Errorf("passkeys = %d; want the laptop and the phone, unchanged", n)
	}
	audits := e.passkeyAudits()
	if last := audits[len(audits)-1]; last.Result != audit.ResultFailure || last.Detail != "session ended before the passkey was stored" {
		t.Errorf("last passkey_add audit = %+v; want the refused add", last)
	}
	if got := e.auditsOf(audit.ActionPasskeyRemove); len(got) != 0 {
		t.Errorf("passkey_remove audits = %+v; want none", got)
	}
}

// bumpOnUse is a store on which the account's sessions end while a passkey
// sign-in is between verifying the passkey and issuing tokens, as when a
// passkey change commits on another request at that moment.
type bumpOnUse struct{ *passkeytest.Store }

func (b bumpOnUse) RecordPasskeyUse(ctx context.Context, credentialID []byte, use auth.PasskeyUse) error {
	if err := b.Store.RecordPasskeyUse(ctx, credentialID, use); err != nil {
		return err
	}
	cred, err := b.PasskeyByCredentialID(ctx, credentialID)
	if err != nil {
		return err
	}
	_, err = b.BumpSessionEpoch(ctx, cred.UserID)
	return err
}

// A passkey sign-in starts its session at the epoch it read before
// verifying the passkey, so a change that ends the account's sessions while
// the sign-in is in flight ends the new session too.
func TestPasskeyLogin_RacingChangeEndsNewSession(t *testing.T) {
	e := newPasskeyEnroll(t)
	_, laptop, _ := e.enroll(t, "admin", "password1234", "Laptop")
	svc, err := passkey.New(passkey.Config{RPID: loginRPID, Origins: []string{loginOrigin}, DisplayName: "k8sCenter"},
		bumpOnUse{e.store}, e.store.Users())
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Passkeys = svc

	token := passkeyAccessToken(t, &passkeyLogin{srv: e.srv, signer: laptop})
	if code := get(t, e.srv, "/api/v1/auth/stepup", token); code != http.StatusUnauthorized {
		t.Errorf("/auth/stepup with the raced sign-in's token = %d; want 401", code)
	}
}

// A store that cannot be read refuses the removal, and an alert that
// cannot be sent does not undo it (KTD20).
func TestRemovePasskey_StoreAndAlertFailures(t *testing.T) {
	e := newPasskeyEnroll(t)
	token, _, _ := e.enroll(t, "admin", "password1234", "Laptop")
	phoneID := decodeAdded(t, e.add(t, token, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone")).Passkey.ID

	working := e.srv.Passkeys
	e.srv.Passkeys = passkeyServiceOver(t, failingPasskeyList{emptyStore()})
	if w := e.remove(token, phoneID); w.Code != http.StatusInternalServerError {
		t.Errorf("unreadable store = %d %s; want 500", w.Code, w.Body.String())
	}
	e.srv.Passkeys = working

	e.alerts.err = errors.New("notification store down")
	if w := e.remove(token, phoneID); w.Code != http.StatusOK {
		t.Errorf("remove with alerts failing = %d %s; want 200", w.Code, w.Body.String())
	}
	if n := e.count(t, e.adminID); n != 1 {
		t.Errorf("passkeys = %d; want 1", n)
	}
}

func acceptedPasskeysOf(t *testing.T, srv *Server, token string) acceptedPasskeys {
	t.Helper()
	w := serve(srv, authedRequest(http.MethodGet, "/api/v1/auth/me/passkeys/accepted", token, ""))
	var resp struct {
		Data acceptedPasskeys `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("accepted = %d %s; want 200", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
	return resp.Data
}

// Covers R9's data: the caller gets the RP ID, their user handle and
// exactly their current passkeys' credential ids, base64url encoded; an
// account without passkeys gets an empty list; an unreadable store is 503.
func TestAcceptedPasskeys(t *testing.T) {
	e := newPasskeyEnroll(t)
	token, laptop, _ := e.enroll(t, "admin", "password1234", "Laptop")
	phone := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
	phoneID := decodeAdded(t, e.add(t, token, phone, "Phone")).Passkey.ID
	// Bob's passkey must not appear in admin's list.
	e.enroll(t, "bob", "password5678", "Bob's key")

	enc := base64.RawURLEncoding.EncodeToString
	got := acceptedPasskeysOf(t, e.srv, token)
	if got.RPID != loginRPID || got.UserID != enc(laptop.UserHandle) ||
		!slices.Equal(got.CredentialIDs, []string{enc(laptop.CredID), enc(phone.CredID)}) {
		t.Errorf("accepted = %+v; want admin's handle and both passkeys", got)
	}

	// After a removal the list is what the server still accepts.
	w := e.remove(token, phoneID)
	var removed struct {
		Data passkeyRemoved `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &removed) != nil {
		t.Fatalf("remove = %d %s", w.Code, w.Body.String())
	}
	if got := acceptedPasskeysOf(t, e.srv, removed.Data.AccessToken); !slices.Equal(got.CredentialIDs, []string{enc(laptop.CredID)}) {
		t.Errorf("after removing the phone: %+v; want only the laptop", got.CredentialIDs)
	}

	if _, err := e.srv.LocalAuth.CreateUser(context.Background(), "carol", "password9999", []string{"viewer"}, nil); err != nil {
		t.Fatal(err)
	}
	none := signInAs(t, e.srv, "carol", "password9999")
	w = serve(e.srv, authedRequest(http.MethodGet, "/api/v1/auth/me/passkeys/accepted", none, ""))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"userId":"","credentialIds":[]`) {
		t.Errorf("an account without passkeys = %d %s; want no handle and an empty list", w.Code, w.Body.String())
	}

	e.srv.Passkeys = passkeyServiceOver(t, failingPasskeyList{emptyStore()})
	if w := serve(e.srv, authedRequest(http.MethodGet, "/api/v1/auth/me/passkeys/accepted", none, "")); w.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable store = %d; want 503", w.Code)
	}
}
