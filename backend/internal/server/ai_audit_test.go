package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
)

const (
	aiAuditPath     = "/api/v1/ai/admin/audit"
	aiRetentionPath = "/api/v1/ai/admin/retention"
)

func aiAuditServer(t *testing.T, svc *ai.Service) (*Server, *auth.User, *auth.User) {
	t.Helper()
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	admin := &auth.User{ID: "admin", Username: "admin", KubernetesUsername: "admin", Roles: []string{"admin"}, Provider: "local", SessionID: "admin-session"}
	user := &auth.User{ID: "user", Username: "user", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, Provider: "local", SessionID: "session"}
	return srv, admin, user
}

func TestAIAuditAdmin(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	off := testServer(t)
	for _, path := range []string{aiAuditPath, aiRetentionPath} {
		for _, tc := range []struct {
			s    *Server
			who  *auth.User
			want int
		}{{off, admin, 404}, {srv, nil, 401}, {srv, user, 403}, {srv, admin, 200}} {
			rec := aiRequest(t, tc.s, tc.who, "GET", path, "")
			if rec.Code != tc.want || (tc.want == 200 && rec.Header().Get("Cache-Control") != "no-store") {
				t.Errorf("%s = %d (%s), want %d", path, rec.Code, rec.Header().Get("Cache-Control"), tc.want)
			}
		}
	}
	put := func(who *auth.User, body string) *httptest.ResponseRecorder {
		return aiRequest(t, srv, who, "PUT", aiRetentionPath, body)
	}
	const update = `{"days":1,"revision":1}`
	if put(user, update).Code != 403 {
		t.Fatal("non-admin retention update not forbidden")
	}
	initial := aiRequest(t, srv, admin, "GET", aiRetentionPath, "")
	if !strings.Contains(initial.Body.String(), `"days":90`) {
		t.Fatalf("default = %s", initial.Body.String())
	}
	for _, body := range []string{`{"days":0,"revision":1}`, `{"days":3651,"revision":1}`, `{"days":1}`, `{"days":4,"days":2,"revision":1}`, `{"days":1,"revision":1,"actorId":"admin"}`} {
		if rec := put(admin, body); rec.Code != 400 {
			t.Errorf("invalid update = %d", rec.Code)
		}
	}
	if rec := put(admin, update); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"revision":2`) {
		t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
	}
	if put(admin, update).Code != 409 {
		t.Fatal("stale revision accepted")
	}
	if rec := put(admin, `{"days":3650,"revision":2}`); rec.Code != 200 {
		t.Fatal("upper bound rejected")
	}
}

type aiAuditFixture struct {
	events    []contract.AuditEntry
	filter    contract.AuditFilter
	retention contract.Retention
	fail      string
}

func (a *aiAuditFixture) Record(_ context.Context, e contract.AuditEntry) error {
	if e.Phase == a.fail {
		return errors.New("secret-canary")
	}
	if err := e.Validate(); err != nil {
		return err
	}
	a.events = append(a.events, e)
	return nil
}
func (a *aiAuditFixture) ListAudit(_ context.Context, f contract.AuditFilter) ([]contract.AuditEntry, error) {
	a.filter = f
	return a.events, nil
}
func (a *aiAuditFixture) Retention(context.Context) (contract.Retention, error) {
	return a.retention, nil
}
func (a *aiAuditFixture) SetRetention(_ context.Context, r contract.Retention) error {
	if r.Revision != a.retention.Revision {
		return contract.ErrConflict
	}
	r.Revision++
	a.retention = r
	return nil
}

func TestAIAuditFilters(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, admin, _ := aiAuditServer(t, svc)
	audit := svc.Audit.(*aiAuditFixture)
	const id = "35c5b5ad-506f-4054-b1a2-0305b7e5f320"
	get := func(q string) int { return aiRequest(t, srv, admin, "GET", aiAuditPath+"?"+q, "").Code }
	if get("actorId=alice&action=policy.replace&clusterId=local&operationId="+id+"&limit=100&since=2025-01-01T00:00:00Z&before=2026-01-01T00:00:00Z") != 200 {
		t.Fatal("valid filters rejected")
	}
	f := audit.filter
	if f.ActorID != "alice" || f.Action != "policy.replace" || f.ClusterID != "local" || f.OperationID != id || f.Limit != 100 || f.Since.Year() != 2025 || f.Before.Year() != 2026 {
		t.Fatalf("filters = %+v", f)
	}
	for _, q := range []string{"actorId=", "limit=0", "limit=101", "limit=1&limit=2", "before=yesterday", "since=2025-01-01T00:00:00Z&before=2024-01-01T00:00:00Z", "operationId=invalid", "action=bad", "unknown=true", "clusterId=%00", "actorId=%zz"} {
		if got := get(q); got != 400 || audit.filter != f {
			t.Fatalf("invalid filter %q = %d, filter %+v", q, got, audit.filter)
		}
	}
}

func TestAIAuditMandatory(t *testing.T) {
	svc, c := aiFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	a := svc.Audit.(*aiAuditFixture)
	const id = "35c5b5ad-506f-4054-b1a2-0305b7e5f320"
	policy := strings.Replace(grantBody, "{", `{"operationId":"`+id+`",`, 1)
	policy = strings.Replace(policy, `"m"`, `"secret-canary"`, 1)
	const retention = `{"days":3,"revision":1}`
	request := func(who *auth.User, method, path, body string, want int) {
		t.Helper()
		rec := aiRequest(t, srv, who, method, path, body)
		if rec.Code != want || want != 200 && strings.Contains(rec.Body.String(), "secret-canary") {
			t.Fatalf("%s = %d, want %d or error leaked", path, rec.Code, want)
		}
	}
	a.fail = "attempt"
	request(admin, "PUT", adminPath, policy, 503)
	request(admin, "PUT", aiRetentionPath, retention, 503)
	if svc.Store.(*aiMemoryStore).p.Revision != 0 || a.retention.Days != 90 {
		t.Fatal("unaudited write")
	}
	a.fail = ""
	request(user, "PUT", adminPath, policy, 403)
	request(admin, "PUT", adminPath, policy, 200)
	request(admin, "PUT", adminPath, policy, 409)
	request(user, "POST", capsPath, `{"grantId":"secret-canary"}`, 403)
	request(user, "POST", capsPath, `{"prompt":"secret-canary"}`, 400)
	request(admin, "PUT", aiRetentionPath, retention, 200)
	a.fail = "attempt"
	request(user, "POST", capsPath, grantRequest, 503)
	if len(c.dyn.Actions()) != 0 {
		t.Fatal("unaudited Kubernetes read")
	}
	a.fail = ""
	request(user, "POST", capsPath, grantRequest, 200)
	expected := []string{"success", "conflict", "denied", "failure", "success", "success"}
	if len(a.events) != 2*len(expected) {
		t.Fatalf("events = %d", len(a.events))
	}
	for i, want := range expected {
		before, after := a.events[2*i], a.events[2*i+1]
		if before.Phase != "attempt" || after.Phase != "outcome" || before.AttemptID != after.AttemptID || before.OperationID != after.OperationID || after.Outcome != want || before.ActorID != after.ActorID {
			t.Fatalf("audit pair %d: %+v %+v", i, before, after)
		}
	}
	if a.events[1].OperationID != id || a.events[1].ActorID != "admin" || a.events[1].Action != "policy.replace" || a.events[5].Verdict != "deny" || a.events[9].Action != "retention.update" || a.events[9].ClusterID != "" {
		t.Fatal("incorrect audit metadata")
	}
	e := a.events[11]
	if e.ActorID != "user" || e.Action != "eligibility.check" || e.ClusterID != "local" || e.Verdict != "allow" || e.AgentRev != 1 || e.PolicyRev != 1 || e.RouteRev != 1 {
		t.Fatalf("decision = %+v", e)
	}
	for raw, got := range map[string]string{"personal": e.RouteID, "agent": e.AgentID, "secret-canary": e.Model} {
		if got != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(raw))) {
			t.Fatal("missing or incorrect opaque fingerprint")
		}
	}
	raw, _ := json.Marshal(a.events)
	if strings.Contains(string(raw), "secret-canary") {
		t.Fatal("request data in audit")
	}
	a.fail = "outcome"
	request(user, "POST", capsPath, grantRequest, 503)
	svc.Audit = nil
	request(admin, "GET", aiAuditPath, "", 503)
	request(user, "POST", capsPath, grantRequest, 503)
}
func TestAIAuditClusterHeader(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, admin, _ := aiAuditServer(t, svc)
	srv.Config.AI.EncryptionKey = ""
	srv.Config.AI.KeyFile = "/mounted/keys"
	tok, err := srv.TokenManager.IssueAccessToken(admin)
	if err != nil {
		t.Fatal(err)
	}
	const remote = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		header, recorded string
		status           int
	}{
		{"secret-canary", "", 400},
		{remote, remote, 409},
	} {
		req := httptest.NewRequest("PUT", adminPath, strings.NewReader(grantBody))
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Cluster-ID", tc.header)
		rec := httptest.NewRecorder()
		srv.Router.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("policy PUT = %d, want %d", rec.Code, tc.status)
		}
		a := svc.Audit.(*aiAuditFixture)
		if len(a.events) != 2 || a.events[0].ClusterID != tc.recorded || a.events[1].ClusterID != tc.recorded {
			t.Fatal("incorrect cluster recorded")
		}
		a.events = nil
	}
	if svc.Store.(*aiMemoryStore).p.Revision != 0 {
		t.Fatal("unexpected local write")
	}
}

func TestAIAuditFailedOutcome(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, admin, _ := aiAuditServer(t, svc)
	a := svc.Audit.(*aiAuditFixture)
	a.fail = "outcome"
	rec := aiRequest(t, srv, admin, "PUT", aiRetentionPath, `{"days":7,"revision":1}`)
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "secret-canary") || strings.Contains(rec.Body.String(), "revision") || a.retention.Days != 7 || len(a.events) != 1 || a.events[0].Phase != "attempt" {
		t.Fatal("missing attempt or incorrect response after committed write")
	}
	a.fail = ""
	if retry := aiRequest(t, srv, admin, "PUT", aiRetentionPath, `{"days":7,"revision":1}`); retry.Code != 409 {
		t.Fatalf("stale retry = %d", retry.Code)
	}
}

func TestAIAuditAdmission(t *testing.T) {
	svc, c := aiFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	a := svc.Audit.(*aiAuditFixture)
	synctest.Test(t, func(t *testing.T) {
		check := func(who *auth.User, method, path, body string, want int) {
			t.Helper()
			rec := aiRequest(t, srv, who, method, path, body)
			if rec.Code != want {
				t.Fatalf("%s = %d, want %d", path, rec.Code, want)
			}
			if want == 429 && (!strings.Contains(rec.Body.String(), "ai_rate_limited") || rec.Header().Get("Cache-Control") != "no-store") {
				t.Fatalf("unexpected rate limit response: %s", rec.Body.String())
			}
		}
		const retention = `{"days":1,"revision":1}`
		for range 35 {
			check(user, "PUT", adminPath, grantBody, 403)
			check(user, "PUT", aiRetentionPath, retention, 403)
		}
		if len(a.events) != 0 {
			t.Fatal("unauthorized flood reached audit")
		}
		for range 30 {
			check(admin, "PUT", adminPath, "{", 400)
			check(admin, "PUT", aiRetentionPath, "{", 400)
		}
		check(admin, "PUT", adminPath, grantBody, 429)
		check(admin, "PUT", aiRetentionPath, retention, 429)
		if len(a.events) != 120 || svc.Store.(*aiMemoryStore).p.Revision != 0 || a.retention.Days != 90 {
			t.Fatal("over-limit request wrote data")
		}
		time.Sleep(time.Second)
		check(admin, "PUT", adminPath, grantBody, 200)
		check(admin, "PUT", aiRetentionPath, retention, 200)
		for range 60 {
			check(user, "POST", capsPath, "{", 400)
		}
		check(user, "POST", capsPath, grantRequest, 429)
		if len(a.events) != 244 || len(c.dyn.Actions()) != 0 {
			t.Fatal("over-limit request reached audit or Kubernetes")
		}
		time.Sleep(250 * time.Millisecond)
		check(user, "POST", capsPath, grantRequest, 200)
		check(user, "POST", capsPath, grantRequest, 429)
		if len(a.events) != 246 || len(c.dyn.Actions()) != 1 {
			t.Fatal("unexpected activity after refill")
		}
	})
}
