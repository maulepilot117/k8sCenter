package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestAITeamTimeline(t *testing.T) {
	svc, _ := aiFixture(t)
	s, owner, viewer := aiAuditServer(t, svc)
	for _, u := range []*auth.User{owner, viewer} {
		s.Sessions.Store(auth.RefreshSession{Token: u.SessionID, UserID: u.ID, SessionID: u.SessionID, Provider: u.Provider, ExpiresAt: time.Now().Add(time.Hour)})
	}
	db := &knowledgeHTTPStore{}
	a := &shareHTTPAuthority{}
	k := &knowledge.Knowledge{Store: db, Authority: a, Cluster: "local"}
	parent := uuid.NewString()
	path := "/api/v1/ai/investigations/" + parent
	for _, route := range []struct{ method, suffix string }{
		{"GET", "/timeline"}, {"POST", "/annotations"}, {"POST", "/exports"},
	} {
		if rec := aiRequest(t, s, nil, route.method, path+route.suffix, ""); rec.Code != 401 {
			t.Fatalf("unauthenticated %s: %d", route.suffix, rec.Code)
		}
	}
	check := func(actor *auth.User, op, id, body string, status int) string {
		t.Helper()
		params := chi.NewRouteContext()
		params.URLParams.Add("id", id)
		ctx := context.WithValue(t.Context(), chi.RouteCtxKey, params)
		method, url := "POST", "/"
		switch op {
		case "timeline":
			method, url = "GET", "/?share="+db.item.ID
		case "updateShare":
			method = "PATCH"
			params.URLParams.Add("item", db.item.ID)
		}
		r := httptest.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
		if op == "invite" {
			r.Header.Set("Idempotency-Key", newKnowledgeKey())
		}
		w := httptest.NewRecorder()
		s.serveKnowledge(w, r, actor, k, op)
		got := w.Body.String()
		if w.Code != status || strings.Contains(got, "private-grant") || status != 200 && strings.Contains(got, "canary") {
			t.Fatalf("%s: %d %s", op, w.Code, got)
		}
		return got
	}
	check(owner, "invite", parent, `{"audience":{"groups":["ops"]},"content":"canary summary"}`, 200)
	db.item.Sources[0].Checks = []knowledge.Check{{Kind: "pod", Target: "app/web"}}
	timeline := check(viewer, "timeline", parent, "", 200)
	if !strings.Contains(timeline, `"target":"app/web"`) || !strings.Contains(timeline, `"annotations":[]`) {
		t.Fatal(timeline)
	}
	check(viewer, "timeline", uuid.NewString(), "", 404)
	comment := fmt.Sprintf(`{"shareId":%q,"revision":1,"content":"canary note"}`, db.item.ID)
	report := fmt.Sprintf(`{"shareId":%q,"revision":2}`, db.item.ID)
	check(viewer, "annotate", uuid.NewString(), comment, 404)
	check(viewer, "annotate", parent, strings.Replace(comment, "canary note", strings.Repeat("a", 1025), 1), 400)
	db.item.Sources = append(db.item.Sources, knowledge.Source{Grant: "private-grant-2", Scope: contract.Scope{ActorID: owner.ID, InvestigationID: parent, ClusterID: k.Cluster, Generation: "gen", BindingID: "binding", PolicyRev: 2}})
	check(viewer, "timeline", parent, "", 404)
	check(viewer, "annotate", parent, comment, 404)
	db.item.Sources = db.item.Sources[:1]
	audit := svc.Audit.(*aiAuditFixture)
	audit.fail = "outcome"
	check(viewer, "annotate", parent, comment, 503)
	audit.fail = ""
	if db.item.Revision != 1 {
		t.Fatal("published without audit")
	}
	got := check(viewer, "annotate", parent, comment, 200)
	if !strings.Contains(got, "canary note") || !strings.Contains(got, `"authorId":"`+viewer.ID+`"`) || db.item.Revision != 2 {
		t.Fatal(got)
	}
	for _, read := range []func(context.Context, *auth.User, string) (knowledge.Memory, error){k.Export, k.ForModel, k.Resume} {
		m, err := read(t.Context(), viewer, db.item.ID)
		if err != nil || len(m.Annotations) != 0 || m.Content != "canary summary" {
			t.Fatalf("comment escaped the timeline: %v", err)
		}
	}
	check(viewer, "annotate", parent, comment, 409)
	check(owner, "report", parent, strings.Replace(report, `"revision":2`, `"revision":1`, 1), 409)
	if got = check(owner, "report", parent, report, 200); !strings.Contains(got, `"report":`) || strings.Count(got, "canary note") != 2 || strings.Count(got, "canary summary") != 2 {
		t.Fatal(got)
	}
	if payload, _ := json.Marshal(audit.events); strings.Contains(string(payload), "canary") {
		t.Fatal("unsafe audit")
	}
	savedGroups := viewer.KubernetesGroups
	viewer.KubernetesGroups = nil
	check(viewer, "report", parent, report, 404)
	viewer.KubernetesGroups = savedGroups
	svc.Audit = revokingAudit{svc.Audit, a}
	check(viewer, "report", parent, report, 404)
	a.revoked = false
	check(viewer, "timeline", parent, "", 404)
	a.revoked = false
	svc.Audit = audit
	check(owner, "updateShare", parent, `{"audience":{"groups":["ops","new"]},"content":"corrected","revision":2}`, 200)
	if got = check(viewer, "timeline", parent, "", 200); strings.Contains(got, "canary") || !strings.Contains(got, "corrected") {
		t.Fatal(got)
	}
}
