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
	"time"

	"github.com/go-webauthn/webauthn/protocol"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	"github.com/kubecenter/kubecenter/internal/notifications"
)

// newEnrollLinks is newPasskeyEnroll with the admin signed in with a
// step-up window, so links can be issued.
func newEnrollLinks(t *testing.T) (*passkeyEnroll, string) {
	t.Helper()
	e := newPasskeyEnroll(t)
	return e, signInAs(t, e.srv, "admin", "password1234")
}

func (e *passkeyEnroll) issueLink(adminToken, userID string) *httptest.ResponseRecorder {
	return serve(e.srv, authedRequest(http.MethodPost, "/api/v1/users/"+userID+"/enrollment-link", adminToken, ""))
}

// linkToken issues a link for userID and returns its token.
func (e *passkeyEnroll) linkToken(t *testing.T, adminToken, userID string) string {
	t.Helper()
	w := e.issueLink(adminToken, userID)
	var resp struct {
		Data enrollmentLinkIssued `json:"data"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("issue link: %d %s", w.Code, w.Body.String())
	}
	_, token, ok := strings.Cut(resp.Data.URL, "#")
	if !ok {
		t.Fatalf("link %q has no fragment", resp.Data.URL)
	}
	return token
}

// enrollPost posts to a public enrollment route the way the browser does.
func (e *passkeyEnroll) enrollPost(t *testing.T, path string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return (&passkeyLogin{srv: e.srv}).post("/enroll/"+path, passkeytest.MustJSON(t, body), nil)
}

func (e *passkeyEnroll) enrollBegin(t *testing.T, token string) (string, *protocol.CredentialCreation) {
	t.Helper()
	w := e.enrollPost(t, "begin", map[string]any{"token": token})
	var resp struct {
		Data struct {
			CeremonyID string                      `json:"ceremonyId"`
			Options    protocol.CredentialCreation `json:"options"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Data.CeremonyID == "" {
		t.Fatalf("enroll begin: %d %s", w.Code, w.Body.String())
	}
	handle, err := base64.RawURLEncoding.DecodeString(fmt.Sprint(resp.Data.Options.Response.User.ID))
	if err != nil {
		t.Fatal(err)
	}
	resp.Data.Options.Response.User.ID = protocol.URLEncodedBase64(handle)
	return resp.Data.CeremonyID, &resp.Data.Options
}

func (e *passkeyEnroll) enrollFinish(t *testing.T, token, ceremonyID string, credential []byte, name string) *httptest.ResponseRecorder {
	t.Helper()
	return e.enrollPost(t, "finish", map[string]any{
		"token": token, "ceremonyId": ceremonyID, "credential": json.RawMessage(credential), "name": name,
	})
}

// enroll runs a whole enrollment with signer.
func (e *passkeyEnroll) enrollWith(t *testing.T, token string, signer *passkeytest.Authenticator, name string) *httptest.ResponseRecorder {
	t.Helper()
	id, creation := e.enrollBegin(t, token)
	return e.enrollFinish(t, token, id, signer.Create(t, creation), name)
}

// enrolledToken decodes a successful enrollment's access token.
func enrolledToken(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var resp struct {
		Data sessionTokens `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Data.AccessToken == "" ||
		resp.Data.ExpiresIn != int(auth.AccessTokenLifetime.Seconds()) {
		t.Fatalf("enroll finish = %d %s; want 200 with tokens", w.Code, w.Body.String())
	}
	return resp.Data.AccessToken
}

func TestIssueEnrollmentLinkPendingOnly(t *testing.T) {
	e, admin := newEnrollLinks(t)
	u, err := e.srv.LocalAuth.CreateUserWithoutPassword(t.Context(), "awaiting", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	post := func(query string) *httptest.ResponseRecorder {
		return serve(e.srv, authedRequest(http.MethodPost, "/api/v1/users/"+u.ID+"/enrollment-link?"+query, admin, ""))
	}
	w := post("pendingOnly=1")
	var resp struct {
		Data enrollmentLinkIssued `json:"data"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("pending link: %d", w.Code)
	}
	_, token, _ := strings.Cut(resp.Data.URL, "#")
	id, creation := e.enrollBegin(t, token)
	enrolledToken(t, e.enrollFinish(t, token, id, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin).Create(t, creation), "Laptop"))
	if w := post("pendingOnly=1"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "no longer awaiting") {
		t.Fatalf("completed account: %d", w.Code)
	}
	if w := post("pendingOnly=1&pendingOnly=0"); w.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous condition: %d", w.Code)
	}
	if n := len(e.auditsOf(audit.ActionEnrollmentLinkIssue)); n != 1 {
		t.Errorf("issued links after conflicts: %d", n)
	}
	if w := e.issueLink(admin, u.ID); w.Code != http.StatusCreated {
		t.Fatalf("generic recovery: %d", w.Code)
	}
}

// Covers R10/R12 and KTD11 for issuing: an admin with a step-up window gets
// a link on the configured origin, valid for the enroll TTL and never
// cached; the issue is audited without the token. Other callers are
// refused.
func TestIssueEnrollmentLink(t *testing.T) {
	e, admin := newEnrollLinks(t)
	w := e.issueLink(admin, e.bobID)
	var resp struct {
		Data enrollmentLinkIssued `json:"data"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("issue = %d %s; want 201", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
	token, ok := strings.CutPrefix(resp.Data.URL, loginOrigin+"/enroll#")
	if !ok || len(token) != 43 {
		t.Errorf("url = %q; want %s/enroll#<43-character token>", resp.Data.URL, loginOrigin)
	}
	if left := time.Until(resp.Data.ExpiresAt); left < auth.EnrollLinkTTL-time.Minute || left > auth.EnrollLinkTTL {
		t.Errorf("expires in %v; want about %v", left, auth.EnrollLinkTTL)
	}
	issues := e.auditsOf(audit.ActionEnrollmentLinkIssue)
	if len(issues) != 1 || issues[0].User != "admin" || issues[0].ResourceKind != "User" || issues[0].ResourceName != e.bobID ||
		!strings.HasPrefix(issues[0].Detail, "expires ") {
		t.Errorf("enrollment_link_issue audits = %+v; want one for bob by admin with the expiry", issues)
	}
	all, _ := json.Marshal(e.audit.snapshot())
	if strings.Contains(string(all), token) {
		t.Error("the audit log holds the link's token")
	}

	if w := e.issueLink(admin, "no-such-user"); w.Code != http.StatusNotFound {
		t.Errorf("unknown account = %d; want 404", w.Code)
	}
	bob := signInAs(t, e.srv, "bob", "password5678")
	if w := e.issueLink(bob, e.adminID); w.Code != http.StatusForbidden {
		t.Errorf("non-admin = %d; want 403", w.Code)
	}
	// A link needs a saved hostname to point at, and one that can be read.
	bound := e.srv.Passkeys
	e.srv.Passkeys = passkeysBoundTo("", nil, e.store)
	if w := e.issueLink(admin, e.bobID); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), `"reason":"`+reasonPasskeysNotConfigured+`"`) ||
		!strings.Contains(w.Body.String(), "save the passkey hostname") {
		t.Errorf("no saved hostname = %d %s; want 409 %s pointing at Settings", w.Code, w.Body.String(), reasonPasskeysNotConfigured)
	}
	e.srv.Passkeys = passkeysUnreadable(e.store)
	if w := e.issueLink(admin, e.bobID); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "try again") {
		t.Errorf("unreadable hostname = %d %s; want 503 asking to try again", w.Code, w.Body.String())
	}
	e.srv.Passkeys = bound
	serve(e.srv, authedRequest(http.MethodDelete, "/api/v1/auth/stepup", admin, ""))
	assertStepUpRequired(t, e.issueLink(admin, e.bobID), auth.StepUpMethodPassword)
}

// Covers AE3, F5 and R12/R20/R21 on a password account: a superseded link
// fails; the current one registers a passkey, turns the password off, ends
// the account's other sessions, signs the holder in as the account, alerts
// the owner and is audited; it cannot be used twice.
func TestEnroll_SupersededThenCurrent(t *testing.T) {
	e, admin := newEnrollLinks(t)
	bobsSession := signInAs(t, e.srv, "bob", "password5678")
	a := e.linkToken(t, admin, e.bobID)
	b := e.linkToken(t, admin, e.bobID)

	if w := e.enrollPost(t, "begin", map[string]any{"token": a}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid or has expired") {
		t.Errorf("begin with superseded link A = %d %s; want 400", w.Code, w.Body.String())
	}
	id, creation := e.enrollBegin(t, b)
	w := e.enrollFinish(t, b, id, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin).Create(t, creation), "Laptop")
	token := enrolledToken(t, w)
	if refreshCookie(w) == "" {
		t.Error("no refresh cookie")
	}
	if claims, err := e.srv.TokenManager.ValidateAccessToken(token); err != nil || claims.Subject != e.bobID {
		t.Errorf("signed in as %+v, %v; want bob", claims, err)
	}
	if code := get(t, e.srv, "/api/v1/auth/stepup", token); code != http.StatusOK {
		t.Errorf("/auth/stepup with the new token = %d; want 200", code)
	}
	if code := get(t, e.srv, "/api/v1/auth/stepup", bobsSession); code != http.StatusUnauthorized {
		t.Errorf("bob's earlier session = %d; want 401", code)
	}
	if w := passwordLogin(e.srv, "bob", "password5678"); w.Code != http.StatusUnauthorized {
		t.Errorf("bob's password after enrollment = %d; want 401", w.Code)
	}
	if w := e.enrollFinish(t, b, id, []byte(`{"id":"x"}`), "Again"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid or has expired") {
		t.Errorf("finish with the used link = %d %s; want 400", w.Code, w.Body.String())
	}

	var bobs []recordedAlert
	for _, a := range e.alerts.snapshot() {
		if a.userID == e.bobID {
			bobs = append(bobs, a)
		}
	}
	if len(bobs) != 2 || bobs[0] != (recordedAlert{e.bobID, notifications.SecurityEnrollmentLinkUsed, "Laptop", nil}) ||
		bobs[1] != (recordedAlert{e.bobID, notifications.SecurityPasswordRemoved, "", nil}) {
		t.Errorf("bob's alerts = %+v; want enrollment_link_used naming Laptop, then password_removed", bobs)
	}
	uses := e.auditsOf(audit.ActionEnrollmentLinkUse)
	list, _ := e.srv.Passkeys.Passkeys(context.Background(), e.bobID)
	if len(list) != 1 || len(uses) != 1 || uses[0].Result != audit.ResultSuccess || uses[0].User != "bob" ||
		uses[0].ResourceName != list[0].ID || uses[0].Detail != "passkey: Laptop; password sign-in turned off" {
		t.Errorf("enrollment_link_use audits = %+v for passkeys %+v; want one success naming Laptop", uses, list)
	}
}

// A passkey account recovering with a link (F5): its other sessions end
// and the owner is alerted, but no password is turned off.
func TestEnroll_RecoversPasskeyAccount(t *testing.T) {
	e, admin := newEnrollLinks(t)
	_, laptop, _ := e.enroll(t, "bob", "password5678", "Laptop")
	before := len(e.alerts.snapshot())
	bobsSession := passkeyAccessToken(t, &passkeyLogin{srv: e.srv, signer: laptop})

	enrolledToken(t, e.enrollWith(t, e.linkToken(t, admin, e.bobID), passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone"))
	if code := get(t, e.srv, "/api/v1/auth/stepup", bobsSession); code != http.StatusUnauthorized {
		t.Errorf("bob's passkey session after recovery = %d; want 401", code)
	}
	if n := e.count(t, e.bobID); n != 2 {
		t.Errorf("passkeys = %d; want 2: a link does not revoke existing ones", n)
	}
	alerts := e.alerts.snapshot()[before:]
	if len(alerts) != 1 || alerts[0] != (recordedAlert{e.bobID, notifications.SecurityEnrollmentLinkUsed, "Phone", nil}) {
		t.Errorf("alerts = %+v; want only enrollment_link_used naming Phone", alerts)
	}
	if uses := e.auditsOf(audit.ActionEnrollmentLinkUse); len(uses) != 1 || uses[0].Detail != "passkey: Phone" {
		t.Errorf("enrollment_link_use audits = %+v; want one naming Phone only", uses)
	}
}

// Covers KTD11's one error: an unknown, malformed, superseded or used link,
// or one whose account was deleted, gets the same body from begin and from
// finish. (Expiry maps to the same service error; the service tests cover
// it.)
func TestEnroll_InvalidLinksLookAlike(t *testing.T) {
	e, admin := newEnrollLinks(t)
	superseded := e.linkToken(t, admin, e.bobID)
	current := e.linkToken(t, admin, e.bobID)
	enrolledToken(t, e.enrollWith(t, current, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Laptop"))
	unknown := base64.RawURLEncoding.EncodeToString(make([]byte, 32)) // well formed, never issued
	if err := e.srv.LocalAuth.Store().Create(context.Background(), auth.UserRecord{ID: "carol-id", Username: "carol", K8sUsername: "carol", Roles: []string{"viewer"}}); err != nil {
		t.Fatal(err)
	}
	deleted := e.linkToken(t, admin, "carol-id")
	if err := e.srv.LocalAuth.Store().Delete(context.Background(), "carol-id"); err != nil {
		t.Fatal(err)
	}

	want, _ := json.Marshal(enrollLinkInvalid)
	for name, token := range map[string]string{
		"unknown": unknown, "malformed": "not a token", "empty": "", "superseded": superseded, "used": current, "account deleted": deleted,
	} {
		for _, w := range []*httptest.ResponseRecorder{
			e.enrollPost(t, "begin", map[string]any{"token": token}),
			e.enrollPost(t, "finish", map[string]any{"token": token, "ceremonyId": "abc-123", "credential": map[string]string{"id": "x"}, "name": "Key"}),
		} {
			if w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != string(want) {
				t.Errorf("%s: %d %s; want 400 %s", name, w.Code, w.Body.String(), want)
			}
		}
	}
	if alerts := len(e.alerts.snapshot()); alerts != 2 {
		t.Errorf("alerts = %d; want only the one enrollment's two", alerts)
	}
}

// A finish the passkey service refuses stores nothing and keeps the link
// usable: a bad name, a response that does not verify (audited), a passkey
// already registered (audited), or a malformed body.
func TestEnroll_Refusals(t *testing.T) {
	e, admin := newEnrollLinks(t)
	laptop := passkeytest.NewAuthenticator(t, loginRPID, loginOrigin)
	enrolledToken(t, e.enrollWith(t, e.linkToken(t, admin, e.bobID), laptop, "Laptop"))
	token := e.linkToken(t, admin, e.bobID)

	id, creation := e.enrollBegin(t, token)
	response := laptop.Create(t, creation)
	if w := e.enrollFinish(t, token, id, response, " "); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), `"message":"`+auth.ErrPasskeyNameInvalid.Error()+`"`) {
		t.Errorf("blank name = %d %s; want 400", w.Code, w.Body.String())
	}
	if w := e.enrollFinish(t, token, id, response, "Laptop again"); w.Code != http.StatusConflict {
		t.Errorf("a registered passkey = %d %s; want 409", w.Code, w.Body.String())
	}
	id, _ = e.enrollBegin(t, token)
	if w := e.enrollFinish(t, token, id, []byte(`{"id":"x"}`), "Phone"); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "could not be verified") {
		t.Errorf("a response that does not verify = %d %s; want 400", w.Code, w.Body.String())
	}
	for name, body := range map[string]map[string]any{
		"bad ceremony id": {"token": token, "ceremonyId": "not a ceremony!", "credential": map[string]string{"id": "x"}},
		"no credential":   {"token": token, "ceremonyId": "abc-123"},
	} {
		if w := e.enrollPost(t, "finish", body); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid request body") {
			t.Errorf("%s = %d %s; want 400 invalid request body", name, w.Code, w.Body.String())
		}
	}
	if w := (&passkeyLogin{srv: e.srv}).post("/enroll/begin", []byte(`{`), nil); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "invalid request body") {
		t.Errorf("malformed begin = %d %s; want 400 invalid request body", w.Code, w.Body.String())
	}

	uses := e.auditsOf(audit.ActionEnrollmentLinkUse)
	if len(uses) != 3 || uses[1].Result != audit.ResultFailure || uses[1].User != "bob" || uses[1].Detail != "passkey already registered" ||
		uses[2].Result != audit.ResultFailure || uses[2].Detail != "passkey registration failed" {
		t.Errorf("enrollment_link_use audits = %+v; want the success, then the duplicate and the failed verification", uses)
	}
	if n := e.count(t, e.bobID); n != 1 {
		t.Errorf("passkeys = %d; want 1", n)
	}
	enrolledToken(t, e.enrollWith(t, token, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone"))
}

// A link for a new account with no password signs its holder in and alerts
// only that a link was used.
func TestEnroll_NewAccount(t *testing.T) {
	e, admin := newEnrollLinks(t)
	if err := e.srv.LocalAuth.Store().Create(context.Background(), auth.UserRecord{ID: "carol-id", Username: "carol", K8sUsername: "carol", Roles: []string{"viewer"}}); err != nil {
		t.Fatal(err)
	}
	token := enrolledToken(t, e.enrollWith(t, e.linkToken(t, admin, "carol-id"), passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone"))
	if claims, err := e.srv.TokenManager.ValidateAccessToken(token); err != nil || claims.Subject != "carol-id" || claims.Username != "carol" {
		t.Errorf("signed in as %+v, %v; want carol", claims, err)
	}
	if alerts := e.alerts.snapshot(); len(alerts) != 1 || alerts[0] != (recordedAlert{"carol-id", notifications.SecurityEnrollmentLinkUsed, "Phone", nil}) {
		t.Errorf("alerts = %+v; want only enrollment_link_used", alerts)
	}
	if uses := e.auditsOf(audit.ActionEnrollmentLinkUse); len(uses) != 1 || uses[0].User != "carol" || uses[0].Detail != "passkey: Phone" {
		t.Errorf("enrollment_link_use audits = %+v; want carol's, naming Phone only", uses)
	}
}

func (e *passkeyEnroll) createUser(adminToken, body string) *httptest.ResponseRecorder {
	return serve(e.srv, authedRequest(http.MethodPost, "/api/v1/users", adminToken, body))
}

// Covers F2 and R10: while passkeys are available an admin creates a user
// without a password and gets their enrollment link; the user cannot sign
// in until they use it, and then signs in with the passkey they registered.
// A password is refused.
func TestCreateUser_PasskeysAvailable(t *testing.T) {
	e, admin := newEnrollLinks(t)

	if w := e.createUser(admin, `{"username":"dave","password":"password1234","roles":["viewer"]}`); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "without a password") {
		t.Errorf("a password while passkeys are available = %d %s; want 400", w.Code, w.Body.String())
	}
	if _, err := e.srv.LocalAuth.Store().GetByUsername(context.Background(), "dave"); err == nil {
		t.Error("the refused user was created")
	}

	w := e.createUser(admin, `{"username":"carol","roles":["viewer"]}`)
	var resp struct {
		Data struct {
			ID             string               `json:"id"`
			Username       string               `json:"username"`
			EnrollmentLink enrollmentLinkIssued `json:"enrollmentLink"`
		} `json:"data"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Data.Username != "carol" {
		t.Fatalf("create = %d %s; want 201 for carol", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
	token, ok := strings.CutPrefix(resp.Data.EnrollmentLink.URL, loginOrigin+"/enroll#")
	if !ok || len(token) != 43 || time.Until(resp.Data.EnrollmentLink.ExpiresAt) < auth.EnrollLinkTTL-time.Minute {
		t.Fatalf("enrollment link = %+v; want a 24-hour link on the configured origin", resp.Data.EnrollmentLink)
	}
	rec, err := e.srv.LocalAuth.Store().GetByID(context.Background(), resp.Data.ID)
	if err != nil || rec.PasswordPHC != nil {
		t.Fatalf("stored carol = %+v, %v; want no password", rec, err)
	}
	creates := e.auditsOf(audit.ActionCreate)
	if len(creates) != 1 || creates[0].ResourceName != "carol" || !strings.HasSuffix(creates[0].Detail, "; no password, awaiting passkey enrollment") {
		t.Errorf("create audits = %+v; want carol's, noting she awaits enrollment", creates)
	}
	if issues := e.auditsOf(audit.ActionEnrollmentLinkIssue); len(issues) != 1 || issues[0].ResourceName != resp.Data.ID || issues[0].User != "admin" {
		t.Errorf("enrollment_link_issue audits = %+v; want one for carol by admin", issues)
	}

	signedIn := enrolledToken(t, e.enrollWith(t, token, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone"))
	if claims, err := e.srv.TokenManager.ValidateAccessToken(signedIn); err != nil || claims.Subject != resp.Data.ID {
		t.Errorf("signed in as %+v, %v; want carol", claims, err)
	}
	for _, a := range e.alerts.snapshot() {
		if a.event == notifications.SecurityPasswordRemoved {
			t.Errorf("alert %+v: carol never had a password", a)
		}
	}
}

// Before a passkey hostname is saved a password is still required, since no
// link could reach the account, and no link is issued. While the hostname
// cannot be read, nothing is created on a guess.
func TestCreateUser_PasskeysUnavailable(t *testing.T) {
	e, admin := newEnrollLinks(t)
	e.srv.Passkeys = passkeysUnreadable(e.store)
	if w := e.createUser(admin, `{"username":"carol","password":"password1234","roles":["viewer"]}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("create with the hostname unreadable = %d %s; want 503", w.Code, w.Body.String())
	}
	if _, err := e.srv.LocalAuth.Store().GetByUsername(context.Background(), "carol"); err == nil {
		t.Error("carol was created while the passkey hostname could not be read")
	}

	e.srv.Passkeys = passkeysBoundTo("", nil, e.store)
	if w := e.createUser(admin, `{"username":"carol","roles":["viewer"]}`); w.Code != http.StatusBadRequest ||
		!strings.Contains(w.Body.String(), "password must be 8-128 characters") {
		t.Errorf("no password without passkeys = %d %s; want 400", w.Code, w.Body.String())
	}
	w := e.createUser(admin, `{"username":"carol","password":"password1234","roles":["viewer"]}`)
	if w.Code != http.StatusCreated || strings.Contains(w.Body.String(), "enrollmentLink") {
		t.Errorf("with a password = %d %s; want 201 without a link", w.Code, w.Body.String())
	}
	if w := passwordLogin(e.srv, "carol", "password1234"); w.Code != http.StatusOK {
		t.Errorf("carol's password sign-in = %d; want 200", w.Code)
	}
	if n := len(e.auditsOf(audit.ActionEnrollmentLinkIssue)); n != 0 {
		t.Errorf("enrollment_link_issue audits = %d; want 0", n)
	}
}

// When the link cannot be issued the account still exists, without a
// password, and the admin is told to issue a link for it.
func TestCreateUser_LinkFailure(t *testing.T) {
	e, admin := newEnrollLinks(t)
	// A hostname without an origin: no link can be built (only a test can
	// put one in force; saving one is refused).
	e.srv.Passkeys = passkeysBoundTo(loginRPID, nil, e.store)
	w := e.createUser(admin, `{"username":"carol","roles":["viewer"]}`)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "issue a new link") {
		t.Errorf("create with no origin = %d %s; want 500 telling the admin to issue a link", w.Code, w.Body.String())
	}
	if rec, err := e.srv.LocalAuth.Store().GetByUsername(context.Background(), "carol"); err != nil || rec.PasswordPHC != nil {
		t.Errorf("carol = %+v, %v; want her created without a password", rec, err)
	}
}
