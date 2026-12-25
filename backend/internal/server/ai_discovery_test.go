package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type deniedCatalog struct {
	*setupProbeFixture
	status int
}

func (d *deniedCatalog) BindCatalog(ctx context.Context, actor string, c contract.Connection, target string, check func(context.Context) error) (ai.CloudBinding, error) {
	b, err := d.setupProbeFixture.BindCatalog(ctx, actor, c, target, check)
	b.Provider = d
	return b, err
}

func (d *deniedCatalog) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := d.setupProbeFixture.RoundTrip(r)
	if err == nil {
		res.StatusCode = d.status
	}
	return res, err
}

func TestAIModelDiscoveryCatalogFailure(t *testing.T) {
	svc, _, _ := settingsFixture(t)
	srv, admin, _ := aiAuditServer(t, svc)
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return admin, time.Now().Add(time.Hour), nil
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
		b := &deniedCatalog{&setupProbeFixture{catalog: "secret-canary"}, status}
		setup := modelSetup{svc: svc, binder: b}
		req := httptest.NewRequestWithContext(auth.ContextWithUser(t.Context(), admin), "POST", modelsPath+"/discover", strings.NewReader("{}"))
		rec := httptest.NewRecorder()
		srv.aiAudited(rec, req, "connection.test", &struct{}{}, func(u *auth.User, e *contract.AuditEntry) (any, error) {
			e.RouteID, e.RouteRev = templateID, 1
			return setup.catalog(req.Context(), u, contract.Connection{ID: templateID, Revision: 1, Kind: "anthropic"}, nil)
		})
		body := rec.Body.String()
		if b.gets != 1 || b.paid != 0 || rec.Code != 503 || !strings.Contains(body, `"reason":"catalog_unavailable"`) || strings.Contains(body, "secret-canary") {
			t.Fatalf("upstream %d: GETs=%d, paid=%d, response=%d %s", status, b.gets, b.paid, rec.Code, body)
		}
	}
}
