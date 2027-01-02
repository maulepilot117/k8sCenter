package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/internal/store"
)

func TestManagedAdministratorReview(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db := modelChoiceDB(t)
	policy := store.NewAccessStore(db.Pool)
	must(policy.ConfigurePilot(ctx, true))
	template := testServer(t)
	local := auth.NewLocalProvider(store.NewUserStore(db.Pool), template.Logger)
	registry := auth.NewProviderRegistry()
	registry.RegisterCredential("local", "Local", local)
	srv := New(Deps{Pilot: &ManagedAccess{Policy: policy}, Config: template.Config, Logger: template.Logger, TokenManager: template.TokenManager, LocalAuth: local, AuthRegistry: registry, OIDCStateStore: auth.NewOIDCStateStore(), Sessions: auth.NewSessionStore(), AuditLogger: template.AuditLogger, RateLimiter: middleware.NewRateLimiter(), ReadyFn: func() bool { return true }})
	token, _ := loginAdmin(t, srv)
	member, err := local.CreateUser(ctx, "regular", "password1234", []string{"viewer"}, nil)
	must(err)
	signIn := func(epoch int64, admin bool) (string, string) {
		t.Helper()
		u, err := local.Authenticate(ctx, auth.Credentials{Username: "regular", Password: "password1234"})
		must(err)
		if u.SessionEpoch != epoch || !slices.Contains(u.Roles, "viewer") || slices.Contains(u.Roles, "admin") != admin {
			t.Fatalf("roles=%v epoch=%d", u.Roles, u.SessionEpoch)
		}
		accessToken, refresh, err := srv.issueSignInTokens(httptest.NewRecorder(), u, false, u.SessionEpoch)
		must(err)
		status := 403
		if admin {
			status = 200
		}
		if w := serve(srv, authedRequest("GET", "/api/v1/admin/access/principals", accessToken, "")); w.Code != status {
			t.Fatalf("directory status %d want %d: %s", w.Code, status, w.Body)
		}
		return accessToken, refresh
	}
	ended := func(accessToken, refresh string) {
		t.Helper()
		if w := serve(srv, authedRequest("GET", "/api/v1/auth/me", accessToken, "")); w.Code != 401 {
			t.Fatalf("old token returned %d", w.Code)
		}
		if _, err := policy.ReadAccessSession(ctx, refresh, false); !errors.Is(err, auth.ErrSessionNotFound) {
			t.Fatalf("old session: %v", err)
		}
	}
	epoch := member.SessionEpoch
	current, refresh := signIn(epoch, false)
	snap, err := policy.ShadowSnapshot(ctx)
	must(err)
	var adminID, id string
	for _, p := range snap.Principals {
		if p.Subject == member.ID {
			id = p.ID
		} else if p.PlatformAdmin {
			adminID = p.ID
		}
	}
	if id == "" || adminID == "" {
		t.Fatal("missing principal")
	}
	preview := func(c access.Change, status int) access.Review {
		t.Helper()
		c.Reason = "test change"
		b, err := json.Marshal(c)
		must(err)
		w := serve(srv, authedRequest("POST", "/api/v1/admin/access/preview", token, string(b)))
		if w.Code != status {
			t.Fatalf("preview: %d want %d: %s", w.Code, status, w.Body)
		}
		var out struct{ Data access.Review }
		if status == 200 {
			must(json.Unmarshal(w.Body.Bytes(), &out))
			if len(out.Data.Targets)+len(out.Data.Effects) != 0 || !slices.Equal(out.Data.Change.Administrators, c.Administrators) {
				t.Fatal("unexpected role preview")
			}
		}
		return out.Data
	}
	commit := func(review access.Review, status int) {
		t.Helper()
		req := authedRequest("POST", "/api/v1/admin/access/commit", token, fmt.Sprintf(`{"previewId":%q}`, review.ID))
		req.Header.Set("Idempotency-Key", uuid.NewString())
		if w := serve(srv, req); w.Code != status {
			t.Fatalf("commit: %d want %d: %s", w.Code, status, w.Body)
		}
	}
	promote := access.Change{Administrators: []access.AdministratorEdit{{PrincipalID: id, Action: "promote"}}}
	demote := access.Change{Administrators: []access.AdministratorEdit{{PrincipalID: id, Action: "demote"}}}
	self := access.Change{Administrators: []access.AdministratorEdit{{PrincipalID: adminID, Action: "demote"}}}
	suspend := access.Change{Suspend: []access.Suspension{{PrincipalID: id, Suspend: true}}}
	preview(promote, 428)
	grantStepUp(t, srv, token)
	if w := serve(srv, authedRequest("POST", "/api/v1/users", token, `{"username":"other","roles":["admin"],"password":"password1234"}`)); w.Code != 400 {
		t.Fatal(w.Code, w.Body)
	}
	preview(self, 409)
	preview(demote, 400)
	review := preview(promote, 200)
	if _, err := policy.ReadAccessSession(ctx, refresh, false); err != nil {
		t.Fatal("preview invalidated session", err)
	}
	commit(review, 200)
	ended(current, refresh)
	current, refresh = signIn(epoch+1, true)
	preview(promote, 400)
	preview(access.Change{Administrators: self.Administrators, Suspend: suspend.Suspend}, 409)
	stale := preview(self, 200)
	commit(preview(suspend, 200), 200)
	ended(current, refresh)
	commit(stale, 409)
	preview(self, 409)
	commit(preview(access.Change{Suspend: []access.Suspension{{PrincipalID: id, Suspend: false}}}, 200), 200)
	ended(current, refresh)
	current, refresh = signIn(epoch+3, true)
	commit(preview(demote, 200), 200)
	ended(current, refresh)
	signIn(epoch+4, false)
	preview(self, 409)
}
