package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// authedRequest creates an authenticated request with the given method, path, and optional body.
func authedRequest(method, path, token string, body string) *http.Request {
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	var req *http.Request
	if reader != nil {
		req = httptest.NewRequest(method, path, reader)
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	return req
}

func TestHandleListUsers(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	// Create a second user
	_, err := srv.LocalAuth.CreateUser(context.Background(), "viewer", "password1234", []string{"viewer"}, nil)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	req := authedRequest(http.MethodGet, "/api/v1/users", token, "")
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Data     []auth.UserRecord `json:"data"`
		Metadata *api.Metadata     `json:"metadata"`
	}
	body := w.Body.String()
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Metadata.Total != 2 {
		t.Errorf("expected 2 users, got %d", resp.Metadata.Total)
	}
	// No password data in the response. Checked on the raw body: decoding
	// into UserRecord could never show it, since the field is json:"-".
	for _, leak := range []string{"argon2id", "passwordPHC", "password_phc"} {
		if strings.Contains(body, leak) {
			t.Errorf("user list response contains %q: %s", leak, body)
		}
	}
}

func TestHandleDeleteUser(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	// Create a user to delete
	user, err := srv.LocalAuth.CreateUser(context.Background(), "to-delete", "password1234", []string{"viewer"}, nil)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// The user holds an open step-up window that must end with the account.
	if _, err := srv.StepUpGrants.Grant(context.Background(), "victim-session", user.ID, auth.StepUpMethodPassword, auth.StepUpWindow); err != nil {
		t.Fatalf("Grant: %v", err)
	}

	req := authedRequest(http.MethodDelete, "/api/v1/users/"+user.ID, token, "")
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", w.Code, w.Body.String())
	}

	// Verify user is gone
	_, err = srv.LocalAuth.Store().GetByID(context.Background(), user.ID)
	if err == nil {
		t.Error("user should be deleted but was found")
	}
	if _, ok, _ := srv.StepUpGrants.Active(context.Background(), "victim-session", user.ID); ok {
		t.Error("deleted user's step-up window survived")
	}
}

func TestHandleDeleteUser_SelfDelete(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	// Get admin user ID
	users, _ := srv.LocalAuth.Store().List(context.Background())
	var adminID string
	for _, u := range users {
		if u.Username == "admin" {
			adminID = u.ID
			break
		}
	}

	req := authedRequest(http.MethodDelete, "/api/v1/users/"+adminID, token, "")
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for self-delete, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleDeleteUser_LastAdmin(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	// Create a second admin so the first admin can make the request
	admin2, err := srv.LocalAuth.CreateUser(context.Background(), "admin2", "password1234", []string{"admin"}, nil)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Delete admin2 — should succeed (2 admins remain → 1)
	req := authedRequest(http.MethodDelete, "/api/v1/users/"+admin2.ID, token, "")
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for deleting second admin, got %d: %s", w.Code, w.Body.String())
	}

	// Now create a non-admin and try to delete the last admin (self-delete guard fires first)
	// Instead, create another admin, login as them, and try to delete the original last admin
	admin3, err := srv.LocalAuth.CreateUser(context.Background(), "admin3", "password1234", []string{"admin"}, nil)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Get original admin ID
	users, _ := srv.LocalAuth.Store().List(context.Background())
	var origAdminID string
	for _, u := range users {
		if u.Username == "admin" {
			origAdminID = u.ID
			break
		}
	}

	// Login as admin3
	body := `{"username":"admin3","password":"password1234"}`
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Requested-With", "XMLHttpRequest")
	lw := httptest.NewRecorder()
	srv.Router.ServeHTTP(lw, loginReq)
	var loginResp struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	json.NewDecoder(lw.Body).Decode(&loginResp)
	token3 := loginResp.Data.AccessToken
	grantStepUp(t, srv, token3)

	// Delete original admin — should succeed (2 admins: admin + admin3)
	req = authedRequest(http.MethodDelete, "/api/v1/users/"+origAdminID, token3, "")
	w = httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", w.Code, w.Body.String())
	}

	// Now admin3 is the last admin. Try self-delete — should get self-delete error (409)
	req = authedRequest(http.MethodDelete, "/api/v1/users/"+admin3.ID, token3, "")
	w = httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 for last admin self-delete, got %d: %s", w.Code, w.Body.String())
	}
}

// oidcAdminToken signs in an admin from an identity provider, with an open
// step-up window. It is not a local account, so the last-admin guard never
// counts it: deleting local admins as it is the case the guard exists for.
func oidcAdminToken(t *testing.T, srv *Server) string {
	t.Helper()
	sid, err := auth.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	token, err := srv.TokenManager.IssueAccessToken(&auth.User{
		ID: "oidc:idp:olga", Username: "olga", Provider: "oidc", Roles: []string{"admin"}, SessionID: sid,
	})
	if err != nil {
		t.Fatal(err)
	}
	grantStepUp(t, srv, token)
	return token
}

func deleteUser(srv *Server, token, id string) *httptest.ResponseRecorder {
	return serve(srv, authedRequest(http.MethodDelete, "/api/v1/users/"+id, token, ""))
}

// The last local admin able to sign in stays: one with a password is kept
// while the only other admin is awaiting enrollment, and the last admin by
// role is kept whatever it holds.
func TestHandleDeleteUser_KeepsAnAdminAbleToSignIn(t *testing.T) {
	srv := testServer(t)
	ctx := context.Background()
	loginAdmin(t, srv)
	olga := oidcAdminToken(t, srv)
	admin, err := srv.LocalAuth.Store().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.LocalAuth.Store().Create(ctx, auth.UserRecord{ID: "pending", Username: "pending", Roles: []string{"admin"}}); err != nil {
		t.Fatal(err)
	}

	if w := deleteUser(srv, olga, admin.ID); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), auth.ErrLastAdmin.Error()) {
		t.Errorf("deleting the last admin with a password = %d %s; want 409", w.Code, w.Body.String())
	}
	if w := deleteUser(srv, olga, "pending"); w.Code != http.StatusNoContent {
		t.Errorf("deleting the admin awaiting enrollment = %d %s; want 204", w.Code, w.Body.String())
	}
	if w := deleteUser(srv, olga, admin.ID); w.Code != http.StatusConflict {
		t.Errorf("deleting the only admin = %d %s; want 409", w.Code, w.Body.String())
	}
	if w := deleteUser(srv, olga, "missing"); w.Code != http.StatusNotFound {
		t.Errorf("deleting a missing user = %d; want 404", w.Code)
	}
}

// A passkey counts as a way in: an admin who signs in only with a passkey is
// the last one able to sign in while the other admin awaits enrollment, and
// a deleted account's passkeys go with it.
func TestHandleDeleteUser_PasskeyAdminCounts(t *testing.T) {
	e := newPasskeyEnroll(t)
	ctx := context.Background()
	admin := signInAs(t, e.srv, "admin", "password1234")
	grantStepUp(t, e.srv, admin)
	decodeAdded(t, e.add(t, admin, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Laptop"))
	if err := e.store.Users().Create(ctx, auth.UserRecord{ID: "pending", Username: "pending", Roles: []string{"admin"}}); err != nil {
		t.Fatal(err)
	}
	olga := oidcAdminToken(t, e.srv)

	if w := deleteUser(e.srv, olga, e.adminID); w.Code != http.StatusConflict {
		t.Errorf("deleting the only admin able to sign in, with a passkey = %d %s; want 409", w.Code, w.Body.String())
	}
	if w := deleteUser(e.srv, olga, "pending"); w.Code != http.StatusNoContent {
		t.Errorf("deleting the admin awaiting enrollment = %d %s; want 204", w.Code, w.Body.String())
	}

	bob := signInAs(t, e.srv, "bob", "password5678")
	grantStepUp(t, e.srv, bob)
	decodeAdded(t, e.add(t, bob, passkeytest.NewAuthenticator(t, loginRPID, loginOrigin), "Phone"))
	if w := deleteUser(e.srv, olga, e.bobID); w.Code != http.StatusNoContent {
		t.Fatalf("deleting a viewer = %d %s; want 204", w.Code, w.Body.String())
	}
	if list, _ := e.store.ListPasskeys(ctx, e.bobID); len(list) != 0 {
		t.Errorf("the deleted viewer's passkeys = %d; want gone", len(list))
	}
}

func TestHandleUpdateUserPassword(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	// Create a user
	user, err := srv.LocalAuth.CreateUser(context.Background(), "testuser", "oldpassword1", []string{"viewer"}, nil)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// Change password
	body := `{"password":"newpassword1"}`
	req := authedRequest(http.MethodPut, "/api/v1/users/"+user.ID+"/password", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// Verify login with new password works
	loginBody := `{"username":"testuser","password":"newpassword1"}`
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Requested-With", "XMLHttpRequest")
	lw := httptest.NewRecorder()
	srv.Router.ServeHTTP(lw, loginReq)

	if lw.Code != http.StatusOK {
		t.Errorf("login with new password failed: %d %s", lw.Code, lw.Body.String())
	}
}

func TestHandleUpdateUserPassword_TooShort(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	user, err := srv.LocalAuth.CreateUser(context.Background(), "testuser", "password1234", []string{"viewer"}, nil)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	body := `{"password":"short"}`
	req := authedRequest(http.MethodPut, "/api/v1/users/"+user.ID+"/password", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short password, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleUsers_NonAdminAccess(t *testing.T) {
	srv := testServer(t)

	// Create admin first (needed for setup)
	_, err := srv.LocalAuth.CreateUser(context.Background(), "admin", "password1234", []string{"admin"}, nil)
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}

	// Create non-admin user
	viewer, err := srv.LocalAuth.CreateUser(context.Background(), "viewer", "password1234", []string{"viewer"}, nil)
	if err != nil {
		t.Fatalf("CreateUser viewer: %v", err)
	}

	// Login as viewer
	body := `{"username":"viewer","password":"password1234"}`
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(body))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Requested-With", "XMLHttpRequest")
	lw := httptest.NewRecorder()
	srv.Router.ServeHTTP(lw, loginReq)
	var loginResp struct {
		Data struct {
			AccessToken string `json:"accessToken"`
		} `json:"data"`
	}
	json.NewDecoder(lw.Body).Decode(&loginResp)
	viewerToken := loginResp.Data.AccessToken

	// All three endpoints should return 403
	endpoints := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/users", ""},
		{http.MethodDelete, "/api/v1/users/" + viewer.ID, ""},
		{http.MethodPut, "/api/v1/users/" + viewer.ID + "/password", `{"password":"newpass123"}`},
	}

	for _, ep := range endpoints {
		req := authedRequest(ep.method, ep.path, viewerToken, ep.body)
		w := httptest.NewRecorder()
		srv.Router.ServeHTTP(w, req)

		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s: expected 403, got %d: %s", ep.method, ep.path, w.Code, w.Body.String())
		}
	}
}

func TestHandleCreateUser(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	body := `{"username":"newuser","password":"password1234","roles":["viewer"]}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Data struct {
			ID          string   `json:"id"`
			Username    string   `json:"username"`
			K8sUsername string   `json:"k8sUsername"`
			K8sGroups   []string `json:"k8sGroups"`
			Roles       []string `json:"roles"`
		} `json:"data"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Data.ID == "" {
		t.Error("expected non-empty id in response")
	}
	if resp.Data.Username != "newuser" {
		t.Errorf("expected username=newuser, got %s", resp.Data.Username)
	}
	if resp.Data.K8sUsername != "newuser" {
		t.Errorf("expected k8sUsername=newuser (default), got %s", resp.Data.K8sUsername)
	}
	if len(resp.Data.K8sGroups) == 0 {
		t.Error("expected k8sGroups in response")
	}
}

func TestHandleCreateUser_GroupReview(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	first, err := testServer(t).LocalAuth.CreateFirstUser(t.Context(), "first", "password1234", []string{"admin"})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.KubernetesGroups) != 1 || first.KubernetesGroups[0] != "k8scenter:users" {
		t.Fatalf("first admin groups = %v", first.KubernetesGroups)
	}
	create := func(name, override string) {
		t.Helper()
		body := `{"username":"` + name + `","password":"password1234"` + override + `}`
		w := httptest.NewRecorder()
		srv.Router.ServeHTTP(w, authedRequest(http.MethodPost, "/api/v1/users", token, body))
		if w.Code != http.StatusCreated {
			t.Fatalf("create %q returned %d: %s", name, w.Code, w.Body.String())
		}
	}
	create("legacy", "")
	srv.Config.Auth.LocalUserGroupReviewed = true
	create("reviewed", "")
	create("custom", `,"k8sGroups":["team-a"]`)
	create("explicit", `,"k8sGroups":["system:authenticated"]`)
	for name, want := range map[string]string{
		"legacy": "system:authenticated", "reviewed": first.KubernetesGroups[0],
		"custom": "team-a", "explicit": "system:authenticated",
	} {
		got, err := srv.LocalAuth.Store().GetByUsername(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.K8sGroups) != 1 || got.K8sGroups[0] != want {
			t.Errorf("%s groups = %v, want [%s]", name, got.K8sGroups, want)
		}
	}

	// No Kubernetes clients or workload bindings exist on this server.
	w := httptest.NewRecorder()
	req := authedRequest(http.MethodPost, "/api/v1/auth/login", "",
		`{"username":"reviewed","password":"password1234"}`)
	req.RemoteAddr = "192.0.2.42:12345" // distinct from the provisioning admin's IP rate limit
	srv.Router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("account-only login returned %d", w.Code)
	}
}

func TestHandleCreateUser_WithK8sIdentity(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	body := `{"username":"oidcuser","password":"password1234","k8sUsername":"oidc:jane@example.com","k8sGroups":["devs","system:authenticated"],"roles":["admin"]}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Data struct {
			K8sUsername string   `json:"k8sUsername"`
			K8sGroups   []string `json:"k8sGroups"`
		} `json:"data"`
	}
	json.NewDecoder(w.Body).Decode(&resp)
	if resp.Data.K8sUsername != "oidc:jane@example.com" {
		t.Errorf("expected custom k8sUsername, got %s", resp.Data.K8sUsername)
	}
	if len(resp.Data.K8sGroups) != 2 {
		t.Errorf("expected 2 k8sGroups, got %d", len(resp.Data.K8sGroups))
	}
}

func TestHandleCreateUser_DuplicateUsername(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	// admin already exists from loginAdmin
	body := `{"username":"admin","password":"password1234"}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateUser_SystemK8sUsername(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	body := `{"username":"testuser","password":"password1234","k8sUsername":"system:admin"}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for system: k8sUsername, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateUser_SystemMastersGroup(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	body := `{"username":"testuser","password":"password1234","k8sGroups":["system:masters"]}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for system:masters group, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateUser_SystemPrefixGroup(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	body := `{"username":"testuser","password":"password1234","k8sGroups":["system:nodes"]}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for system: group prefix, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateUser_InvalidRole(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	body := `{"username":"testuser","password":"password1234","roles":["superuser"]}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid role, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateUser_TooManyGroups(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	// Build JSON with 21 groups
	groups := make([]string, 21)
	for i := range groups {
		groups[i] = "group" + strings.Repeat("x", i)
	}
	groupsJSON, _ := json.Marshal(groups)
	body := `{"username":"testuser","password":"password1234","k8sGroups":` + string(groupsJSON) + `}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for too many groups, got %d: %s", w.Code, w.Body.String())
	}
}

func TestHandleCreateUser_PasswordTooShort(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)

	body := `{"username":"testuser","password":"short"}`
	req := authedRequest(http.MethodPost, "/api/v1/users", token, body)
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for short password, got %d: %s", w.Code, w.Body.String())
	}
}

// Covers R16, R15 and AE11 against the passkey store's password rules.
// While passkeys are available, an admin cannot set a password on an account
// that signs in with a passkey: 409, pointing at an enrollment link, and the
// account is unchanged. Once they are unavailable, the reset deletes its
// passkeys, ends its sessions, says so in the audit entry, and the user
// signs in with the new password.
func TestHandleUpdateUserPassword_AccountWithPasskeys(t *testing.T) {
	e := newPasskeyEnroll(t)
	admin := signInAs(t, e.srv, "admin", "password1234")
	_, bobsKey, _ := e.enroll(t, "bob", "password5678", "Bob's key")
	passkeySignIn := &passkeyLogin{srv: e.srv, signer: bobsKey}
	bobsSession := passkeyAccessToken(t, passkeySignIn)
	reset := func() *httptest.ResponseRecorder {
		return serve(e.srv, authedRequest(http.MethodPut, "/api/v1/users/"+e.bobID+"/password", admin, `{"password":"newpassword1"}`))
	}

	if w := reset(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "enrollment link") {
		t.Fatalf("reset while passkeys are available = %d %s; want 409 pointing at an enrollment link", w.Code, w.Body.String())
	}
	if n := e.count(t, e.bobID); n != 1 {
		t.Errorf("bob's passkeys after a refused reset = %d; want 1", n)
	}
	if w := passwordLogin(e.srv, "bob", "newpassword1"); w.Code != http.StatusUnauthorized {
		t.Errorf("the refused password signs in: %d", w.Code)
	}
	if code := get(t, e.srv, "/api/v1/auth/stepup", bobsSession); code != http.StatusOK {
		t.Errorf("bob's session after a refused reset = %d; want 200", code)
	}

	// A hostname that cannot be read is not "passkeys are not set up": the
	// reset is refused rather than taking bob's passkeys on a guess.
	bound := e.srv.Passkeys
	e.srv.Passkeys = passkeysUnreadable(e.store)
	if w := reset(); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("reset with the passkey hostname unreadable = %d %s; want 503", w.Code, w.Body.String())
	}
	if n := e.count(t, e.bobID); n != 1 {
		t.Errorf("bob's passkeys after the 503 = %d; want 1", n)
	}

	e.srv.Passkeys = passkeysBoundTo("", nil, e.store)
	if w := reset(); w.Code != http.StatusOK {
		t.Fatalf("reset while passkeys are unavailable = %d %s; want 200", w.Code, w.Body.String())
	}
	if n := e.count(t, e.bobID); n != 0 {
		t.Errorf("bob's passkeys after the reset = %d; want 0", n)
	}
	if code := get(t, e.srv, "/api/v1/auth/stepup", bobsSession); code != http.StatusUnauthorized {
		t.Errorf("bob's passkey session after the reset = %d; want 401", code)
	}
	e.srv.Passkeys = bound
	if w := passkeySignIn.signIn(t, bobsKey); w.Code != http.StatusUnauthorized {
		t.Errorf("sign-in with the removed passkey = %d; want 401", w.Code)
	}
	if w := passwordLogin(e.srv, "bob", "newpassword1"); w.Code != http.StatusOK {
		t.Errorf("sign-in with the new password = %d %s; want 200", w.Code, w.Body.String())
	}
	var detail string
	for _, entry := range e.audit.snapshot() {
		if entry.ResourceKind == "User" && entry.ResourceName == e.bobID {
			detail = entry.Detail
		}
	}
	if !strings.Contains(detail, "removed 1 passkey(s)") {
		t.Errorf("audit detail = %q; want it to count the removed passkey", detail)
	}
}

// fakePasskeyAccounts is a PasskeyAccountSource with fixed answers.
type fakePasskeyAccounts struct {
	usage    map[string]auth.PasskeyUsage
	usageErr error
	inv      auth.PasskeyInventory
	invErr   error
}

func (f *fakePasskeyAccounts) PasskeyUsage(context.Context) (map[string]auth.PasskeyUsage, error) {
	return f.usage, f.usageErr
}

func (f *fakePasskeyAccounts) PasskeyInventory(context.Context) (auth.PasskeyInventory, error) {
	return f.inv, f.invErr
}

// listedUserFields is the part of a user-list row that U16 adds.
type listedUserFields struct {
	Username          string     `json:"username"`
	SignInMethod      string     `json:"signInMethod"`
	PasskeyCount      *int       `json:"passkeyCount"`
	PasskeyLastUsedAt *time.Time `json:"passkeyLastUsedAt"`
}

// listUsers lists users as an admin and returns the rows by username, and
// the raw body.
func listUsers(t *testing.T, srv *Server, token string) (map[string]listedUserFields, string) {
	t.Helper()
	w := serve(srv, authedRequest(http.MethodGet, "/api/v1/users", token, ""))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /users = %d %s; want 200", w.Code, w.Body.String())
	}
	var resp struct {
		Data []listedUserFields `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	rows := map[string]listedUserFields{}
	for _, u := range resp.Data {
		rows[u.Username] = u
	}
	return rows, w.Body.String()
}

func TestManagedListUsersEnrollmentSettings(t *testing.T) {
	srv := testServer(t)
	srv.Pilot = &ManagedAccess{}
	srv.PasskeyAccounts = &fakePasskeyAccounts{}
	check := func(status int, available string) {
		t.Helper()
		w := httptest.NewRecorder()
		srv.handleListUsers(w, httptest.NewRequest(http.MethodGet, "/api/v1/users", nil))
		var result struct {
			Metadata map[string]json.RawMessage `json:"metadata"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if w.Code != status || string(result.Metadata["passkeysAvailable"]) != available {
			t.Fatalf("unexpected user listing %d %s", w.Code, w.Body.String())
		}
	}
	srv.Passkeys = passkeysBoundTo("", nil, emptyStore())
	check(http.StatusOK, "false")
	srv.Passkeys = passkeysBoundTo("example.com", []string{"https://example.com"}, emptyStore())
	check(http.StatusOK, "true")
	srv.PasskeyAccounts = &fakePasskeyAccounts{usageErr: errors.New("unavailable")}
	check(http.StatusServiceUnavailable, "")
	srv.PasskeyAccounts = &fakePasskeyAccounts{}
	srv.Passkeys = passkeysUnreadable(emptyStore())
	check(http.StatusServiceUnavailable, "")
	srv.Pilot = nil
	check(http.StatusOK, "")
}

// Covers U16's user list: each account's sign-in method is derived (KTD4:
// any passkey wins, no password and no passkey is awaiting enrollment),
// with its passkey count and latest use.
func TestHandleListUsers_SignInMethod(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	ctx := context.Background()
	both, err := srv.LocalAuth.CreateUser(ctx, "both", "password1234", []string{"viewer"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.LocalAuth.CreateUserWithoutPassword(ctx, "awaiting", []string{"viewer"}, nil); err != nil {
		t.Fatal(err)
	}
	passkeyOnly, err := srv.LocalAuth.CreateUserWithoutPassword(ctx, "passkeyonly", []string{"viewer"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	lastUsed := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv.PasskeyAccounts = &fakePasskeyAccounts{usage: map[string]auth.PasskeyUsage{
		both.ID:        {Count: 1},
		passkeyOnly.ID: {Count: 2, LastUsedAt: &lastUsed},
	}}

	rows, body := listUsers(t, srv, token)
	for _, tc := range []struct {
		user     string
		method   string
		count    int
		lastUsed *time.Time
	}{
		{"admin", "password", 0, nil},
		{"both", "passkey", 1, nil},
		{"awaiting", "awaiting_enrollment", 0, nil},
		{"passkeyonly", "passkey", 2, &lastUsed},
	} {
		got, ok := rows[tc.user]
		switch {
		case !ok:
			t.Errorf("%s is not listed", tc.user)
		case got.SignInMethod != tc.method:
			t.Errorf("%s signInMethod = %q; want %q", tc.user, got.SignInMethod, tc.method)
		case got.PasskeyCount == nil || *got.PasskeyCount != tc.count:
			t.Errorf("%s passkeyCount = %v; want %d", tc.user, got.PasskeyCount, tc.count)
		case (got.PasskeyLastUsedAt == nil) != (tc.lastUsed == nil),
			tc.lastUsed != nil && !got.PasskeyLastUsedAt.Equal(*tc.lastUsed):
			t.Errorf("%s passkeyLastUsedAt = %v; want %v", tc.user, got.PasskeyLastUsedAt, tc.lastUsed)
		}
	}
	for _, leak := range []string{"argon2id", "passwordPHC", "password_phc"} {
		if strings.Contains(body, leak) {
			t.Errorf("user list response contains %q: %s", leak, body)
		}
	}
}

// Covers U16's fallback: without passkey usage the list still answers,
// with no sign-in method rather than a wrong one.
func TestHandleListUsers_WithoutPasskeyUsage(t *testing.T) {
	for name, source := range map[string]PasskeyAccountSource{
		"no source":   nil,
		"read failed": &fakePasskeyAccounts{usageErr: errors.New("database down")},
	} {
		t.Run(name, func(t *testing.T) {
			srv := testServer(t)
			token, _ := loginAdmin(t, srv)
			srv.PasskeyAccounts = source
			rows, body := listUsers(t, srv, token)
			if _, ok := rows["admin"]; !ok {
				t.Fatalf("admin is not listed: %s", body)
			}
			for _, field := range []string{"signInMethod", "passkeyCount", "passkeyLastUsedAt"} {
				if strings.Contains(body, field) {
					t.Errorf("user list carries %s without passkey usage: %s", field, body)
				}
			}
		})
	}
}

// Covers R3 for the user list's banner: the same check as startup, against
// the current configuration, admin only.
func TestHandlePasskeyHealth(t *testing.T) {
	srv := testServer(t)
	token, _ := loginAdmin(t, srv)
	health := func() (int, map[string]json.RawMessage, string) {
		t.Helper()
		w := serve(srv, authedRequest(http.MethodGet, "/api/v1/users/passkey-health", token, ""))
		var resp struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return w.Code, resp.Data, w.Body.String()
	}
	field := func(data map[string]json.RawMessage, key string) string { return string(data[key]) }
	warnings := func(data map[string]json.RawMessage) []string {
		var out []string
		_ = json.Unmarshal(data["warnings"], &out)
		return out
	}
	configured := passkeysBoundTo("k8s.example.com", []string{"https://k8s.example.com"}, emptyStore())

	if code, _, body := health(); code != http.StatusServiceUnavailable {
		t.Errorf("without a source = %d %s; want 503", code, body)
	}

	source := &fakePasskeyAccounts{inv: auth.PasskeyInventory{
		CredentialsByRPID:   map[string]int{"k8s.example.com": 1, "old.example.com": 2},
		PasskeyOnlyAccounts: 3,
	}}
	srv.PasskeyAccounts = source

	srv.Passkeys = configured
	code, data, body := health()
	if code != http.StatusOK {
		t.Fatalf("foreign RP ID = %d %s; want 200", code, body)
	}
	for key, want := range map[string]string{
		"ok": "false", "foreignRpIds": `["old.example.com"]`, "foreignCredentials": "2", "strandedAccounts": "0",
	} {
		if got := field(data, key); got != want {
			t.Errorf("foreign RP ID: %s = %s; want %s", key, got, want)
		}
	}
	if w := warnings(data); len(w) != 1 || !strings.Contains(w[0], "old.example.com") {
		t.Errorf("foreign RP ID warnings = %q; want one naming old.example.com", w)
	}

	srv.Passkeys = passkeysBoundTo("", nil, emptyStore())
	_, data, _ = health()
	for key, want := range map[string]string{
		"ok": "false", "foreignRpIds": "[]", "foreignCredentials": "0", "strandedAccounts": "3",
	} {
		if got := field(data, key); got != want {
			t.Errorf("passkeys unavailable: %s = %s; want %s", key, got, want)
		}
	}
	if w := warnings(data); len(w) != 1 || !strings.Contains(w[0], "3 local account(s)") {
		t.Errorf("passkeys unavailable warnings = %q; want one naming the stranded accounts", w)
	}

	srv.Passkeys = configured
	source.inv = auth.PasskeyInventory{CredentialsByRPID: map[string]int{"k8s.example.com": 4}, PasskeyOnlyAccounts: 3}
	_, data, _ = health()
	for key, want := range map[string]string{"ok": "true", "warnings": "[]", "foreignRpIds": "[]"} {
		if got := field(data, key); got != want {
			t.Errorf("healthy: %s = %s; want %s", key, got, want)
		}
	}

	// An unreadable hostname is not "not set up": reporting every passkey
	// as foreign would be a false alarm.
	srv.Passkeys = passkeysUnreadable(emptyStore())
	if code, _, body := health(); code != http.StatusServiceUnavailable {
		t.Errorf("unreadable hostname = %d %s; want 503", code, body)
	}
	srv.Passkeys = configured

	source.invErr = errors.New("database down")
	if code, _, body := health(); code != http.StatusServiceUnavailable {
		t.Errorf("failed inventory read = %d %s; want 503", code, body)
	}

	if _, err := srv.LocalAuth.CreateUser(context.Background(), "viewer", "password1234", []string{"viewer"}, nil); err != nil {
		t.Fatal(err)
	}
	viewer := signInAs(t, srv, "viewer", "password1234")
	if w := serve(srv, authedRequest(http.MethodGet, "/api/v1/users/passkey-health", viewer, "")); w.Code != http.StatusForbidden {
		t.Errorf("viewer = %d; want 403", w.Code)
	}
}
