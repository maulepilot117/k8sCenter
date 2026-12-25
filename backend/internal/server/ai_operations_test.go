package server

import (
	"context"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
)

func TestAILaunchOperations(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	const path = "/api/v1/ai/admin/operations"
	if got := aiRequest(t, srv, user, "GET", path, "").Code; got != 403 {
		t.Fatalf("user got %d, want 403", got)
	}
	if got := aiRequest(t, srv, admin, "GET", path, "").Code; got != 503 {
		t.Fatalf("missing observer got %d, want 503", got)
	}
	calls := 0
	svc.Operations = func(ctx context.Context) (ai.Operations, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("unbounded read")
		}
		return ai.Operations{Queued: 12, LimitBytes: 268435456}, nil
	}
	audit := svc.Audit.(*aiAuditFixture)
	for _, phase := range []string{"attempt", "outcome", ""} {
		audit.fail = phase
		rec := aiRequest(t, srv, admin, "GET", path, "")
		if rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(rec.Body.String(), "268435456") != (phase == "") || phase != "" && rec.Code != 503 || phase == "" && rec.Code != 200 || phase == "attempt" && calls != 0 {
			t.Fatalf("phase %q %d %s", phase, rec.Code, rec.Body.String())
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}
