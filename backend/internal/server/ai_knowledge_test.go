package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type knowledgeHTTPStore struct {
	ai.ThreadStore
	knowledge.Store
	item      knowledge.Memory
	page      uint16
	full      bool
	published string
}

func (db *knowledgeHTTPStore) PublishKnowledge(ctx context.Context, m knowledge.Memory, e contract.AuditEntry, audit knowledge.Recorder) (knowledge.Memory, error) {
	if m.Revision == 0 && db.published == m.ID {
		return knowledge.Memory{}, contract.ErrConflict
	}
	tx := *db
	saved, err := tx.PutKnowledge(ctx, m)
	if err != nil {
		return knowledge.Memory{}, err
	}
	if err := audit.Record(ctx, e); err != nil {
		return knowledge.Memory{}, err
	}
	tx.published = m.ID
	*db = tx
	return saved, nil
}

func newKnowledgeKey() string {
	return strconv.FormatInt(time.Now().UnixMilli(), 10) + "." + uuid.NewString()
}

func (db *knowledgeHTTPStore) PutKnowledge(_ context.Context, m knowledge.Memory) (knowledge.Memory, error) {
	if db.full {
		return knowledge.Memory{}, &pgconn.PgError{Code: "KC056"}
	}
	if m.Revision != db.item.Revision {
		return knowledge.Memory{}, contract.ErrConflict
	}
	m.Revision++
	m.KeyVersion = 1
	db.item = m
	return m, nil
}
func (db *knowledgeHTTPStore) OwnedKnowledgeIDs(context.Context, string, string, string) ([]string, error) {
	return []string{db.item.ID}, nil
}
func (db *knowledgeHTTPStore) KnowledgeIDs(_ context.Context, _, _ string, _ []string, page uint16) ([]string, error) {
	db.page = page
	return []string{db.item.ID}, nil
}
func (db *knowledgeHTTPStore) CurrentKnowledge(context.Context, string, []string) (map[string]int64, error) {
	return map[string]int64{db.item.ID: db.item.Revision}, nil
}
func (db *knowledgeHTTPStore) KnowledgeMeta(_ context.Context, cluster, id string) (knowledge.Memory, error) {
	m := db.item
	if m.ID != id || m.ClusterID != cluster {
		return knowledge.Memory{}, contract.ErrNoJob
	}
	m.Content = ""
	return m, nil
}
func (db *knowledgeHTTPStore) LoadKnowledge(_ context.Context, _ knowledge.Memory) (knowledge.Memory, error) {
	return db.item, nil
}
func (db *knowledgeHTTPStore) DeleteKnowledge(_ context.Context, cluster, owner, id string, rev int64) error {
	if db.item.OwnerID != owner || db.item.Revision != rev || db.item.ID != id || db.item.ClusterID != cluster {
		return contract.ErrConflict
	}
	db.item = knowledge.Memory{}
	return nil
}

func TestAIKnowledgeRoutes(t *testing.T) {
	const path = "/api/v1/ai/memory"
	svc, _ := aiFixture(t)
	svc.Store.(*aiMemoryStore).p.BindingID = uuid.NewString()
	s, admin, u := aiAuditServer(t, svc)
	db := &knowledgeHTTPStore{}
	svc.Investigations = ai.NewInvestigations(svc, db)
	svc.Investigations.Session = func(_ context.Context, actor, sid string) (*auth.User, time.Time, error) {
		for _, live := range []*auth.User{u, admin} {
			if live.ID == actor && live.SessionID == sid {
				return live, time.Now().Add(time.Hour), nil
			}
		}
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	for _, live := range []*auth.User{u, admin} {
		s.Sessions.Store(auth.RefreshSession{Token: live.SessionID, UserID: live.ID, SessionID: live.SessionID, Provider: live.Provider, ExpiresAt: time.Now().Add(time.Hour)})
	}
	const body = `{"kind":"preference","content":"canary text"}`
	if got := aiRequest(t, s, nil, "GET", path, ""); got.Code != 401 {
		t.Fatal(got.Code)
	}
	check := func(who *auth.User, method, url, data string, want int) string {
		t.Helper()
		rec := aiRequest(t, s, who, method, url, data)
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" || want != 200 && strings.Contains(rec.Body.String(), "canary") {
			t.Fatalf("%s %s: %d %s", method, url, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	check(u, "GET", path+"?query=unsafe", "", 400)
	check(u, "POST", path, `{"kind":"share","content":"unsafe"}`, 400)
	check(u, "POST", path, `{"ownerId":"admin","kind":"preference","content":"unsafe"}`, 400)
	check(u, "POST", path, body, 200)
	detail := path + "/" + db.item.ID
	if owned := check(u, "GET", path+"/owned", "", 200); !strings.Contains(owned, db.item.ID) || strings.Contains(owned, "canary") {
		t.Fatal(owned)
	}
	if owned := check(admin, "GET", path+"/owned", "", 200); strings.Contains(owned, db.item.ID) {
		t.Fatal("foreign management id")
	}
	check(admin, "GET", detail, "", 404)
	for _, got := range []string{check(u, "GET", path, "", 200), check(u, "GET", detail, "", 200), check(u, "GET", detail+"/export", "", 200), check(u, "POST", path+"/search", `{"query":"canary"}`, 200)} {
		if !strings.Contains(got, "canary text") {
			t.Fatal(got)
		}
	}
	if got := check(u, "POST", path+"/search", `{"query":"","page":2}`, 200); db.page != 2 || !strings.Contains(got, "canary text") {
		t.Fatal("unfiltered page", db.page, got)
	}
	for _, invalid := range []string{`{"query":"","page":0}`, `{"query":" ","page":1}`, `{"page":1}`} {
		check(admin, "POST", path+"/search", invalid, 400)
	}
	audit := svc.Audit.(*aiAuditFixture)
	if b, _ := json.Marshal(audit.events); strings.Contains(string(b), "canary") || !strings.Contains(string(b), "knowledge.read") || !strings.Contains(string(b), "knowledge.write") {
		t.Fatal("missing or unsafe audit")
	}
	audit.fail = "outcome"
	check(u, "GET", detail, "", 503)
	audit.fail = ""
	check(u, "PATCH", detail, `{"kind":"preference","content":"corrected","revision":1}`, 200)
	if audit.events[len(audit.events)-1].Target != db.item.ID+"/2" {
		t.Fatal("no revision in correction history")
	}
	db.full = true
	check(u, "PATCH", detail, `{"kind":"preference","content":"limited","revision":2}`, 507)
	check(u, "DELETE", detail, `{"revision":2}`, 200)
	check(u, "GET", detail, "", 404)
	s.Sessions.Revoke(u.SessionID)
	check(u, "POST", path, body, 404)
	if db.item.ID != "" {
		t.Fatal("logged-out write")
	}
}

type shareHTTPAuthority struct {
	revoked bool
	checks  []knowledge.Check
}

func (a *shareHTTPAuthority) SafeContent(string) bool { return true }
func (a *shareHTTPAuthority) Principal(_ context.Context, u *auth.User, _ string) (*auth.User, knowledge.Registration, error) {
	return u, knowledge.Registration{Generation: "gen", BindingID: "binding", PolicyRev: 1}, nil
}
func (a *shareHTTPAuthority) Capture(_ context.Context, u *auth.User, cluster, id string) ([]knowledge.Source, error) {
	return []knowledge.Source{{Grant: "private-grant", Checks: a.checks, Scope: contract.Scope{ActorID: u.ID, InvestigationID: id, Generation: "gen", ClusterID: cluster, BindingID: "binding", PolicyRev: 1}}}, nil
}
func (a *shareHTTPAuthority) AuthorizeSource(context.Context, *auth.User, knowledge.Source) (time.Time, error) {
	if a.revoked {
		return time.Time{}, contract.ErrNoJob
	}
	return time.Now().Add(time.Hour), nil
}

type revokingAudit struct {
	ai.AuditStore
	authority *shareHTTPAuthority
}

func (a revokingAudit) Record(ctx context.Context, e contract.AuditEntry) error {
	if e.Phase == "outcome" {
		a.authority.revoked = true
	}
	return a.AuditStore.Record(ctx, e)
}

func TestAIShareSnapshot(t *testing.T) {
	svc, _ := aiFixture(t)
	s, owner, viewer := aiAuditServer(t, svc)
	for _, u := range []*auth.User{owner, viewer} {
		s.Sessions.Store(auth.RefreshSession{Token: u.SessionID, UserID: u.ID, SessionID: u.SessionID, Provider: u.Provider, ExpiresAt: time.Now().Add(time.Hour)})
	}
	db := &knowledgeHTTPStore{}
	authority := &shareHTTPAuthority{}
	k := &knowledge.Knowledge{Store: db, Authority: authority, Cluster: "local"}
	parent := uuid.NewString()
	check := func(u *auth.User, op, method, id, item, body, query string, status int) string {
		t.Helper()
		params := chi.NewRouteContext()
		params.URLParams.Add("id", id)
		params.URLParams.Add("item", item)
		ctx := context.WithValue(t.Context(), chi.RouteCtxKey, params)
		r := httptest.NewRequestWithContext(ctx, method, "/"+query, strings.NewReader(body))
		if op == "invite" {
			r.Header.Set("Idempotency-Key", newKnowledgeKey())
		}
		w := httptest.NewRecorder()
		s.serveKnowledge(w, r, u, k, op)
		got := w.Body.String()
		if w.Code != status || strings.Contains(got, "private-grant") || status != 200 && strings.Contains(got, "canary") {
			t.Fatalf("%s: %d %s", op, w.Code, got)
		}
		return got
	}
	check(owner, "invite", "POST", parent, "", `{"sourceIds":[],"content":"unsafe"}`, "", 400)
	check(owner, "invite", "POST", parent, "", `{"audience":{"groups":["ops"]},"content":"canary"}`, "", 200)
	item := db.item.ID
	if got := check(viewer, "resume", "GET", parent, item, "", "?after=0", 200); !strings.Contains(got, "canary") || strings.Count(got, "\n") != 1 {
		t.Fatal(got)
	}
	check(viewer, "resume", "GET", parent, item, "", "?after=1", 204)
	check(viewer, "resume", "GET", parent, item, "", "?after=2", 409)
	check(viewer, "resume", "GET", uuid.NewString(), item, "", "?after=0", 404)
	check(owner, "forget", "DELETE", "", item, `{"revision":1}`, "", 404)
	check(owner, "revoke", "DELETE", uuid.NewString(), item, `{"revision":1}`, "", 404)
	check(owner, "correct", "PATCH", "", item, `{"kind":"share","content":"unsafe","revision":1}`, "", 400)
	check(owner, "updateShare", "PATCH", uuid.NewString(), item, `{"content":"unsafe","audience":{"groups":["ops"]},"revision":1}`, "", 400)
	check(owner, "updateShare", "PATCH", parent, item, `{"content":"canary revised","audience":{"groups":["ops"]},"revision":1}`, "", 200)
	check(viewer, "resume", "GET", parent, item, "", "?after=1", 200)
	svc.Audit = revokingAudit{svc.Audit, authority}
	check(viewer, "resume", "GET", parent, item, "", "?after=0", 404)
	authority.revoked = false
	check(viewer, "resume", "GET", parent, item, "", "?after=2", 404)
	check(owner, "revoke", "DELETE", parent, item, `{"revision":2}`, "", 200)
	if db.item.ID != "" {
		t.Fatal("share retained")
	}
}

func TestAIShareRetry(t *testing.T) {
	svc, _ := aiFixture(t)
	s, owner, viewer := aiAuditServer(t, svc)
	s.Sessions.Store(auth.RefreshSession{Token: owner.SessionID, UserID: owner.ID, SessionID: owner.SessionID, Provider: owner.Provider, ExpiresAt: time.Now().Add(time.Hour)})
	db := &knowledgeHTTPStore{}
	k := &knowledge.Knowledge{Store: db, Authority: &shareHTTPAuthority{}, Cluster: "local"}
	parent := uuid.NewString()
	key := newKnowledgeKey()
	const body = `{"audience":{"groups":["ops"]},"content":"canary"}`
	request := func(op, method, item, data, token string, want int) {
		t.Helper()
		params := chi.NewRouteContext()
		if op != "save" {
			params.URLParams.Add("id", parent)
		}
		params.URLParams.Add("item", item)
		ctx := context.WithValue(t.Context(), chi.RouteCtxKey, params)
		r := httptest.NewRequestWithContext(ctx, method, "/", strings.NewReader(data))
		if token != "" {
			r.Header.Set("Idempotency-Key", token)
		}
		w := httptest.NewRecorder()
		s.serveKnowledge(w, r, owner, k, op)
		if w.Code != want || w.Code != 200 && strings.Contains(w.Body.String(), "canary") {
			t.Fatalf("%s: %d %s", op, w.Code, w.Body.String())
		}
	}
	audit := svc.Audit.(*aiAuditFixture)
	audit.fail = "outcome"
	request("invite", "POST", "", body, key, 503)
	if db.item.ID != "" {
		t.Fatal("unaudited share became readable")
	}
	audit.fail = ""
	request("invite", "POST", "", body, "", 400)
	request("invite", "POST", "", body, uuid.NewString(), 400)
	request("invite", "POST", "", body, strconv.FormatInt(time.Now().Add(-2*time.Hour).UnixMilli(), 10)+"."+uuid.NewString(), 400)
	request("invite", "POST", "", body, key, 200)
	item := db.item.ID
	if n := len(audit.events); n < 2 || audit.events[n-2].OperationID != item || audit.events[n-2].Phase != "attempt" ||
		audit.events[n-1].Target != item+"/1" || audit.events[n-1].Outcome != "success" {
		t.Fatal("missing operation identity or duplicate outcome")
	}
	request("invite", "POST", "", body, key, 200)
	request("invite", "POST", "", strings.Replace(body, "canary", "changed", 1), key, 409)
	if db.item.ID != item || db.item.Revision != 1 {
		t.Fatal("replay changed the item")
	}
	if _, err := k.Read(t.Context(), viewer, item); err != nil {
		t.Fatal(err)
	}
	request("revoke", "DELETE", item, `{"revision":1}`, "", 200)
	request("invite", "POST", "", body, key, 409)
	if hits, err := k.Search(t.Context(), viewer, "canary"); len(hits) != 0 || err != nil || db.item.ID != "" {
		t.Fatalf("share remained accessible after revoke, hits=%d err=%v", len(hits), err)
	}
	const shared = `{"kind":"runbook","audience":{"groups":["ops"]},"content":"canary"}`
	request("save", "POST", "", shared, "", 400)
	request("save", "POST", "", shared, key, 409)
	token := newKnowledgeKey()
	request("save", "POST", "", shared, token, 200)
	request("save", "POST", "", shared, token, 200)
	request("save", "POST", "", strings.Replace(shared, "ops", "admins", 1), token, 409)
}
