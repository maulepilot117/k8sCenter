package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	"github.com/kubecenter/kubecenter/internal/notifications"
)

func listUserPasskeys(srv *Server, token, userID string) *httptest.ResponseRecorder {
	return serve(srv, authedRequest(http.MethodGet, "/api/v1/users/"+userID+"/passkeys", token, ""))
}

// revokeUserPasskeys revokes passkeyID, or every passkey when it is empty;
// query is appended as is.
func revokeUserPasskeys(srv *Server, token, userID, passkeyID, query string) *httptest.ResponseRecorder {
	path := "/api/v1/users/" + userID + "/passkeys"
	if passkeyID != "" {
		path += "/" + passkeyID
	}
	return serve(srv, authedRequest(http.MethodDelete, path+query, token, ""))
}

func decodeRevoked(t *testing.T, w *httptest.ResponseRecorder) passkeysRevoked {
	t.Helper()
	var resp struct {
		Data passkeysRevoked `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("revoke = %d %s; want 200", w.Code, w.Body.String())
	}
	return resp.Data
}

// oidcAdmin is an admin who signs in through an identity provider, with a
// step-up window: not a local account, so it never counts as an admin able
// to sign in locally (KTD17).
func oidcAdmin(t *testing.T, srv *Server) string {
	t.Helper()
	sid, err := auth.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	token, err := srv.TokenManager.IssueAccessToken(&auth.User{
		ID: "oidc:idp:root", Username: "root", Provider: "oidc", Roles: []string{"admin"}, SessionID: sid,
	})
	if err != nil {
		t.Fatal(err)
	}
	grantStepUp(t, srv, token)
	return token
}

// Covers R19: an admin sees another account's passkeys, never cached;
// nobody else may.
func TestListUserPasskeys(t *testing.T) {
	e, admin := newEnrollLinks(t)
	bob, _, laptop := e.enroll(t, "bob", "password5678", "Laptop")

	got := decodePasskeyList(t, listUserPasskeys(e.srv, admin, e.bobID))
	if len(got.Data) != 1 || got.Data[0].ID != laptop || got.Data[0].Name != "Laptop" || got.Metadata.Total != 1 {
		t.Errorf("bob's passkeys = %+v; want Laptop", got)
	}
	if w := listUserPasskeys(e.srv, admin, e.bobID); w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", w.Header().Get("Cache-Control"))
	}
	if got := decodePasskeyList(t, listUserPasskeys(e.srv, admin, e.adminID)); len(got.Data) != 0 || got.Metadata.Total != 0 {
		t.Errorf("an account without passkeys = %+v; want an empty list", got)
	}
	if w := listUserPasskeys(e.srv, admin, "no-such-user"); w.Code != http.StatusNotFound {
		t.Errorf("unknown account = %d %s; want 404", w.Code, w.Body.String())
	}
	if w := listUserPasskeys(e.srv, bob, e.adminID); w.Code != http.StatusForbidden {
		t.Errorf("non-admin = %d; want 403", w.Code)
	}
}

// Covers R19-R21: revoking one passkey, then all, each ends the account's
// sessions, is audited per passkey and alerts the owner; revoking what is
// not there is refused, and revoking none still ends the sessions.
func TestRevokeUserPasskeys(t *testing.T) {
	e, admin := newEnrollLinks(t)
	bob, signer, laptop := e.enroll(t, "bob", "password5678", "Laptop")
	if w := e.add(t, bob, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone"); w.Code != http.StatusCreated {
		t.Fatalf("adding Phone = %d %s", w.Code, w.Body.String())
	}
	var phone string
	for _, c := range decodePasskeyList(t, listMyPasskeys(e.srv, bob)).Data {
		if c.Name == "Phone" {
			phone = c.ID
		}
	}
	alertsBefore := len(e.alerts.snapshot())

	w := revokeUserPasskeys(e.srv, admin, e.bobID, phone, "")
	if got := decodeRevoked(t, w); got.Revoked != 1 || got.EnrollmentLink != nil {
		t.Errorf("revoking Phone = %+v; want 1 revoked, no link", got)
	}
	if strings.Contains(w.Body.String(), "enrollmentLink") {
		t.Errorf("a revocation without a link names one: %s", w.Body.String())
	}
	if code := get(t, e.srv, "/api/v1/auth/stepup", bob); code != http.StatusUnauthorized {
		t.Errorf("bob's session after the revocation = %d; want 401", code)
	}
	bob = passkeyAccessToken(t, &passkeyLogin{srv: e.srv, signer: signer})
	if got := decodePasskeyList(t, listMyPasskeys(e.srv, bob)).Data; len(got) != 1 || got[0].ID != laptop {
		t.Errorf("bob's passkeys after revoking Phone = %+v; want Laptop only", got)
	}
	revokes := e.auditsOf(audit.ActionPasskeyRevoke)
	if len(revokes) != 1 || revokes[0].User != "admin" || revokes[0].Result != audit.ResultSuccess ||
		revokes[0].ResourceKind != "Passkey" || revokes[0].ResourceName != phone ||
		revokes[0].Detail != `"Phone" revoked from user `+e.bobID {
		t.Errorf("passkey_revoke audits = %+v; want one for Phone by admin", revokes)
	}
	alerts := e.alerts.snapshot()[alertsBefore:]
	if len(alerts) != 1 || alerts[0] != (recordedAlert{e.bobID, notifications.SecurityPasskeyRemovedByAdmin, "Phone", nil}) {
		t.Errorf("alerts = %+v; want bob told Phone was removed by an admin", alerts)
	}

	if w := revokeUserPasskeys(e.srv, admin, e.bobID, phone, ""); w.Code != http.StatusNotFound ||
		!strings.Contains(w.Body.String(), "passkey not found") {
		t.Errorf("revoking Phone again = %d %s; want 404 passkey not found", w.Code, w.Body.String())
	}
	if w := revokeUserPasskeys(e.srv, admin, "no-such-user", "", ""); w.Code != http.StatusNotFound ||
		!strings.Contains(w.Body.String(), "user not found") {
		t.Errorf("unknown account = %d %s; want 404 user not found", w.Code, w.Body.String())
	}

	// The last one goes too: revoking is how an admin locks out a lost device.
	if got := decodeRevoked(t, revokeUserPasskeys(e.srv, admin, e.bobID, "", "")); got.Revoked != 1 {
		t.Errorf("revoking all = %+v; want 1 revoked", got)
	}
	if code := get(t, e.srv, "/api/v1/auth/stepup", bob); code != http.StatusUnauthorized {
		t.Errorf("bob's session after revoking all = %d; want 401", code)
	}
	if n := len(e.auditsOf(audit.ActionPasskeyRevoke)); n != 2 {
		t.Errorf("passkey_revoke audits = %d; want 2", n)
	}

	// Nothing left to revoke: the sessions still end, and that is audited.
	if got := decodeRevoked(t, revokeUserPasskeys(e.srv, admin, e.bobID, "", "")); got.Revoked != 0 {
		t.Errorf("revoking all of none = %+v; want 0 revoked", got)
	}
	revokes = e.auditsOf(audit.ActionPasskeyRevoke)
	if last := revokes[len(revokes)-1]; len(revokes) != 3 || last.ResourceKind != "User" || last.ResourceName != e.bobID ||
		!strings.Contains(last.Detail, "sessions ended") {
		t.Errorf("passkey_revoke audits = %+v; want a third naming bob's ended sessions", revokes)
	}
	if n := len(e.alerts.snapshot()); n != alertsBefore+2 {
		t.Errorf("alerts = %d; want %d, one per revoked passkey", n, alertsBefore+2)
	}
}

// Revoking needs a step-up window and an admin, and an admin's own passkeys
// are managed from their account page.
func TestRevokeUserPasskeys_Refusals(t *testing.T) {
	e, admin := newEnrollLinks(t)
	bob, _, laptop := e.enroll(t, "bob", "password5678", "Laptop")

	noWindow, _ := signIn(t, e.srv)
	assertStepUpRequired(t, revokeUserPasskeys(e.srv, noWindow, e.bobID, "", ""), auth.StepUpMethodPassword)
	assertStepUpRequired(t, revokeUserPasskeys(e.srv, noWindow, e.bobID, laptop, ""), auth.StepUpMethodPassword)
	if w := revokeUserPasskeys(e.srv, bob, e.adminID, "", ""); w.Code != http.StatusForbidden {
		t.Errorf("non-admin = %d; want 403", w.Code)
	}
	if w := revokeUserPasskeys(e.srv, admin, e.adminID, "", ""); w.Code != http.StatusConflict ||
		!strings.Contains(w.Body.String(), "your account page") {
		t.Errorf("revoking your own = %d %s; want 409", w.Code, w.Body.String())
	}
	if n := e.count(t, e.bobID); n != 1 {
		t.Errorf("bob's passkeys after the refusals = %d; want 1, untouched", n)
	}
	if n := len(e.auditsOf(audit.ActionPasskeyRevoke)); n != 0 {
		t.Errorf("passkey_revoke audits after the refusals = %d; want 0", n)
	}
}

// Covers KTD17 and F5 on the server: the revocation that leaves no admin
// able to sign in is refused with a reason the client acts on, and allowed
// with an enrollment link issued in the same request, which is audited
// without its token and never cached.
func TestRevokeUserPasskeys_LastAdmin(t *testing.T) {
	e, _ := newEnrollLinks(t)
	_, _, _ = e.enroll(t, "admin", "password1234", "Laptop") // the admin's password goes
	root := oidcAdmin(t, e.srv)

	w := revokeUserPasskeys(e.srv, root, e.adminID, "", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"reason":"`+reasonLastAdminPasskeys+`"`) {
		t.Fatalf("revoking the last local admin's passkeys = %d %s; want 409 %s", w.Code, w.Body.String(), reasonLastAdminPasskeys)
	}
	if n := e.count(t, e.adminID); n != 1 {
		t.Errorf("the admin's passkeys after the refusal = %d; want 1", n)
	}

	// A link needs a hostname to point at, checked before anything changes.
	bound := e.srv.Passkeys
	// The refusals match every other passkey route: 409
	// passkeys_not_configured before a hostname is saved, 503 while it cannot
	// be read.
	for name, tc := range map[string]struct {
		svc    *passkey.Service
		code   int
		reason string
	}{
		"no saved hostname":   {passkeysBoundTo("", nil, e.store), http.StatusConflict, reasonPasskeysNotConfigured},
		"unreadable hostname": {passkeysUnreadable(e.store), http.StatusServiceUnavailable, ""},
	} {
		e.srv.Passkeys = tc.svc
		w := revokeUserPasskeys(e.srv, root, e.adminID, "", "?enrollmentLink=1")
		if w.Code != tc.code || (tc.reason != "" && !strings.Contains(w.Body.String(), `"reason":"`+tc.reason+`"`)) {
			t.Errorf("a link with %s = %d %s; want %d %s", name, w.Code, w.Body.String(), tc.code, tc.reason)
		}
	}
	e.srv.Passkeys = bound
	if n := e.count(t, e.adminID); n != 1 {
		t.Errorf("the admin's passkeys after the refusals = %d; want 1", n)
	}

	w = revokeUserPasskeys(e.srv, root, e.adminID, "", "?enrollmentLink=1")
	got := decodeRevoked(t, w)
	if got.Revoked != 1 || got.EnrollmentLink == nil {
		t.Fatalf("revoking with a link = %+v; want 1 revoked and a link", got)
	}
	token, ok := strings.CutPrefix(got.EnrollmentLink.URL, loginOrigin+"/enroll#")
	if !ok || len(token) != 43 {
		t.Errorf("link = %q; want %s/enroll#<token>", got.EnrollmentLink.URL, loginOrigin)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", cc)
	}
	issues := e.auditsOf(audit.ActionEnrollmentLinkIssue)
	if len(issues) != 1 || issues[0].User != "root" || issues[0].ResourceName != e.adminID {
		t.Errorf("enrollment_link_issue audits = %+v; want one for the admin by root", issues)
	}
	all, _ := json.Marshal(e.audit.snapshot())
	if strings.Contains(string(all), token) {
		t.Error("the audit log holds the link's token")
	}
	// The link works: the admin enrolls again.
	enrolledToken(t, e.enrollWith(t, token, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "New laptop"))
}
