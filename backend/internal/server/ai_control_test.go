package server

import (
	"context"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/store"
)

type controlStore struct {
	ai.PolicyStore
	paused bool
	actor  string
	owner  string
}

func (f *controlStore) Overview(_ context.Context, actor, session, cluster string) (store.AIOverview, error) {
	f.owner = actor
	return store.AIOverview{ClusterID: cluster, Generation: "local", Backlog: 11}, nil
}
func (f *controlStore) SubmittedAIWrites(context.Context) ([]store.SubmittedWrite, error) {
	return []store.SubmittedWrite{{ID: "opaque-receipt", State: "uncertain"}}, nil
}
func (f *controlStore) AIPaused(context.Context) (bool, error) { return f.paused, nil }
func (f *controlStore) SetAIPaused(_ context.Context, actor, cluster string, pause bool) (int, error) {
	f.actor, f.paused = actor, pause
	return 3, nil
}
func TestAIControlRoutes(t *testing.T) {
	svc, _ := aiFixture(t)
	repo := &controlStore{PolicyStore: svc.Store}
	svc.Store = repo
	svc.Pause = ai.NewPauseController(t.Context(), repo, nil)
	svc.Operations = func(context.Context) (ai.Operations, error) {
		return ai.Operations{Pressure: ai.PressureStatus{ProcessRSSBytes: 123456}}, nil
	}
	srv, admin, user := aiAuditServer(t, svc)
	const base = "/api/v1/ai/"
	for _, op := range []string{"pause", "resume"} {
		if res := aiRequest(t, srv, user, "POST", base+"admin/"+op, "{}"); res.Code != 403 || repo.actor != "" {
			t.Fatal("user changed global pause")
		}
	}
	for _, body := range []string{"null", `{"actor":"admin"}`} {
		if res := aiRequest(t, srv, admin, "POST", base+"admin/pause", body); res.Code != 400 || repo.paused {
			t.Fatal(res.Code)
		}
	}
	res := aiRequest(t, srv, admin, "POST", base+"admin/pause", "{}")
	if res.Code != 200 || repo.actor != admin.ID || !strings.Contains(res.Body.String(), "opaque-receipt") {
		t.Fatal(res.Code, res.Body)
	}
	for _, path := range []string{"investigations", "investigations/x/messages", "investigations/x/handoffs", "investigations/x/consents", "plans", "plans/x/approve", "connections/x/probe", "me/connections/x/test", "monitors/a/runs/b/approve", "admin/monitors/a/events", "admin/agents/x/test"} {
		res = aiRequest(t, srv, admin, "POST", base+path, "{}")
		if res.Code != 503 || !strings.Contains(res.Body.String(), "ai_paused") {
			t.Fatalf("unfenced %s %d %s", path, res.Code, res.Body)
		}
	}
	res = aiRequest(t, srv, user, "GET", base+"operations", "")
	if res.Code != 200 || repo.owner != user.ID || !strings.Contains(res.Body.String(), `"paused":true`) || strings.Contains(res.Body.String(), "123456") || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(res.Code, res.Body)
	}
	res = aiRequest(t, srv, admin, "GET", base+"operations", "")
	if res.Code != 200 || repo.owner != admin.ID || !strings.Contains(res.Body.String(), "123456") {
		t.Fatal(res.Code, res.Body)
	}
	svc.Audit.(*aiAuditFixture).fail = "outcome"
	if res = aiRequest(t, srv, user, "GET", base+"operations", ""); res.Code != 503 || strings.Contains(res.Body.String(), "backlog") {
		t.Fatal("overview returned with failed audit")
	}
	svc.Audit.(*aiAuditFixture).fail = ""
	if res = aiRequest(t, srv, user, "GET", "/api/v1/auth/stepup", ""); res.Code != 200 {
		t.Fatal("ordinary management unavailable")
	}
	if res = aiRequest(t, srv, admin, "POST", base+"admin/resume", "{}"); res.Code != 200 || repo.paused {
		t.Fatal(res.Code, res.Body)
	}
	if res = aiRequest(t, srv, user, "POST", base+"investigations", "{}"); strings.Contains(res.Body.String(), "ai_paused") {
		t.Fatal("gate did not reopen")
	}
}
