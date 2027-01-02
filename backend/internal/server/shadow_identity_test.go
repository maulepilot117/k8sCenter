package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type inventoryRecorder struct{ seen []access.Identity }

func (r *inventoryRecorder) ObserveIdentity(_ context.Context, id access.Identity) (access.Principal, error) {
	r.seen = append(r.seen, id)
	return access.Principal{}, errors.New("shadow inventory unavailable")
}

func TestShadowSignInNeverChangesLoginOrRefresh(t *testing.T) {
	srv := testServer(t)
	record := &inventoryRecorder{}
	srv.ShadowInventory = record
	token, cookies := loginAdmin(t, srv)
	claims, err := srv.TokenManager.ValidateAccessToken(token)
	if err != nil || len(record.seen) != 1 || record.seen[0].Subject != claims.Subject {
		t.Fatalf("observation mismatch (%v) %+v", err, record.seen)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	srv.Router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || len(record.seen) != 1 {
		t.Fatalf("refresh status %d, observations %d", w.Code, len(record.seen))
	}
}

func TestClusterAccessAdministrationNeedsAdmin(t *testing.T) {
	srv := testServer(t)
	token, err := srv.TokenManager.IssueAccessToken(&auth.User{Provider: "oidc", ID: "viewer", Username: "viewer", Roles: []string{"user"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, rt := range []struct{ method, path string }{
		{"POST", "/api/v1/admin/access/targets"},
		{"DELETE", "/api/v1/admin/access/targets/example"},
		{"PUT", "/api/v1/clusters/example/credential"},
		{"GET", "/api/v1/clusters/example/readiness"},
	} {
		w := serve(srv, authedRequest(rt.method, rt.path, token, ""))
		if w.Code != http.StatusForbidden {
			t.Errorf("%s %s got %d", rt.method, rt.path, w.Code)
		}
	}
}
