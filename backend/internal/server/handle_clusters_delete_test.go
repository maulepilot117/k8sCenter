package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/store"
)

// DELETE /clusters/{id} tells a missing cluster (404) from a database
// failure (500), and never reports the database's own error text.
func TestHandleDeleteCluster_StatusCodes(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		wantStatus int
		wantAudit  int
	}{
		"deleted":   {nil, http.StatusOK, 1},
		"not found": {store.ErrClusterNotFound, http.StatusNotFound, 0},
		"db failed": {errors.New("pq: connection reset by peer"), http.StatusInternalServerError, 0},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &captureAudit{}
			var forgot []string
			s := &Server{
				Config:      &config.Config{ClusterID: "local"},
				Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
				AuditLogger: rec,
				deleteClusterRecord: func(_ context.Context, id string) error {
					if id != "c-1" {
						t.Errorf("deleted id %q, want c-1", id)
					}
					return tc.err
				},
				forgetHelmCluster: func(_ context.Context, id string) { forgot = append(forgot, id) },
			}
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("clusterID", "c-1")
			req := httptest.NewRequest(http.MethodDelete, "/clusters/c-1", nil)
			ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
			req = req.WithContext(auth.ContextWithUser(ctx, &auth.User{Username: "admin", Roles: []string{"admin"}}))
			rr := httptest.NewRecorder()

			s.handleDeleteCluster(rr, req)

			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tc.wantStatus, rr.Body.String())
			}
			if strings.Contains(rr.Body.String(), "pq:") {
				t.Errorf("response leaks the database error: %s", rr.Body.String())
			}
			if got := len(rec.entries); got != tc.wantAudit {
				t.Errorf("audit entries = %d, want %d", got, tc.wantAudit)
			}
			// Helm tracking rows go only when the cluster really went.
			if wantForgot := tc.wantAudit; len(forgot) != wantForgot || (wantForgot == 1 && forgot[0] != "c-1") {
				t.Errorf("helm rows forgotten for %v, want %d call(s) for c-1", forgot, wantForgot)
			}
		})
	}
}
