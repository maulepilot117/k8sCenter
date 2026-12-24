package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

const (
	sharedConnections   = "/api/v1/ai/admin/connections"
	personalConnections = "/api/v1/ai/me/connections"
	connectionID        = "1f14a650-60a0-45d7-87aa-77bdb713931e"
	templateID          = "d69b5c5b-9c6d-4794-80a7-1e5072d82f88"
)

type connectionFixture struct {
	ai.ConnectionStore
	saveErr    error
	actor      string
	saved      contract.Connection
	credential string
	writes     int
	err        error
}

func (f *connectionFixture) Connections(_ context.Context, actor string, shared bool) ([]contract.Connection, error) {
	if shared {
		return []contract.Connection{
			{ID: templateID, Revision: 2, Shared: true, AllowPersonal: true, Kind: "custom", Endpoint: "https://provider.example", HasCredential: true, OwnerID: "hidden-admin"},
			{ID: "11389934-b51a-4bf1-a54a-d51cec124fca", Shared: true, Revision: 3, Kind: "custom", Endpoint: "https://hidden.example"},
			{ID: "hidden-revoked", Shared: true, AllowPersonal: true, Revoked: true},
		}, f.err
	}
	if actor != "user" {
		return nil, errors.New("secret-canary")
	}
	return []contract.Connection{{ID: connectionID, OwnerID: actor, HasCredential: true}, {ID: "hidden-personal", OwnerID: "other"}}, f.err
}
func (f *connectionFixture) SaveConnection(_ context.Context, actor string, c contract.Connection, credential []byte) (contract.Connection, error) {
	f.writes++
	f.actor, f.saved, f.credential = actor, c, string(credential)
	c.ID, c.OwnerID, c.HasCredential = connectionID, "hidden-owner", len(credential) > 0
	c.Revision++
	return c, f.saveErr
}
func (f *connectionFixture) RevokeConnection(_ context.Context, actor string, shared bool, id string, revision int64) error {
	f.writes++
	f.actor, f.saved = actor, contract.Connection{Shared: shared, ID: id, Revision: revision}
	return f.err
}

func TestAIConnectionAPI(t *testing.T) {
	svc, _ := aiFixture(t)
	f := &connectionFixture{}
	svc.Router = &ai.Router{Store: f, Destinations: &ai.DestinationPolicy{}}
	srv, admin, user := aiAuditServer(t, svc)
	audit := svc.Audit.(*aiAuditFixture)
	request := func(u *auth.User, method, path, body string, want int) string {
		t.Helper()
		rec := aiRequest(t, srv, u, method, path, body)
		out := rec.Body.String()
		if rec.Code != want || strings.Contains(out, "secret-canary") || strings.Contains(out, "hidden-owner") || strings.Contains(out, "ownerId") {
			t.Fatalf("%s %s status %d want %d or sensitive response", method, path, rec.Code, want)
		}
		if want == 200 && rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable response")
		}
		return out
	}
	off := testServer(t)
	for _, path := range []string{sharedConnections, personalConnections} {
		if got := aiRequest(t, off, admin, "GET", path, "").Code; got != 404 {
			t.Fatalf("disabled %s = %d", path, got)
		}
	}
	request(nil, "GET", personalConnections, "", 401)
	request(user, "GET", sharedConnections, "", 403)
	request(user, "POST", sharedConnections, "{}", 403)
	request(user, "PUT", sharedConnections+"/"+connectionID, "{}", 403)
	request(user, "DELETE", sharedConnections+"/"+connectionID, `{"revision":1}`, 403)
	adminList := request(admin, "GET", sharedConnections, "", 200)
	if strings.Contains(adminList, "hidden-admin") || strings.Contains(adminList, connectionID) || !strings.Contains(adminList, `"hasCredential":true`) {
		t.Fatal("incorrect admin projection")
	}
	list := request(user, "GET", personalConnections, "", 200)
	if strings.Contains(list, "hidden") || !strings.Contains(list, templateID) || !strings.Contains(list, connectionID) || strings.Count(list, `"hasCredential":true`) != 1 {
		t.Fatal("incorrect personal projection")
	}
	const op = "9ba1d3b7-3a73-4a4a-87ab-0279bbcee130"
	const personal = `{"templateId":"` + templateID + `","templateRev":2,"credential":"secret-canary","operationId":"` + op + `"}`
	out := request(user, "POST", personalConnections, personal, 200)
	if f.actor != "user" || f.saved.Shared || !f.saved.LocalOwner || f.saved.OperationID != op || f.saved.TemplateID != templateID || f.saved.TemplateRev != 2 || f.credential != "secret-canary" || !strings.Contains(out, `"hasCredential":true`) {
		t.Fatal("incorrect personal save")
	}
	if len(audit.events) != 2 || audit.events[0].OperationID != op || audit.events[1].Outcome != "success" || audit.events[0].Action != "connection.create" {
		t.Fatal("missing audited save")
	}
	for _, field := range []string{`"ownerId":"other"`, `"shared":false`, `"localOwner":false`, `"model":"foo"`, `"allowPersonal":false`, `"kind":"custom"`, `"trustRef":null`, `"endpoint":"https://unapproved.example"`, `"path":"/other"`, `"credential":"duplicate"`, `"Credential":"case"`} {
		request(user, "POST", personalConnections, personal[:len(personal)-1]+","+field+"}", 400)
	}
	for _, body := range []string{
		strings.Replace(personal, "secret-canary", strings.Repeat("x", (16<<10)+1), 1),
		strings.Replace(personal, "secret-canary", " ", 1),
		strings.Replace(personal, "secret-canary", "", 1),
		strings.Replace(personal, op, "bad", 1),
		strings.Replace(personal, templateID, "bad", 1),
		strings.Repeat(" ", 128<<10) + personal,
	} {
		request(user, "POST", personalConnections, body, 400)
	}
	request(admin, "POST", sharedConnections, `{"kind":"unknown","endpoint":"https://provider.example"}`, 400)
	request(user, "DELETE", personalConnections+"/"+connectionID, `{"revision":0}`, 400)
	request(user, "PUT", personalConnections+"/"+connectionID, personal, 400)
	if f.writes != 1 {
		t.Fatal("invalid request reached store")
	}
	request(admin, "POST", sharedConnections, `{"kind":"custom","endpoint":"https://provider.example","credential":"secret-canary","allowPersonal":true}`, 200)
	if f.actor != "admin" || !f.saved.Shared || f.saved.LocalOwner || !f.saved.AllowPersonal || f.credential == "" || f.saved.OperationID != audit.events[len(audit.events)-1].OperationID {
		t.Fatal("incorrect admin save")
	}
	request(admin, "PUT", sharedConnections+"/"+connectionID, `{"revision":1,"kind":"custom","endpoint":"https://new.example"}`, 200)
	if f.saved.ID != connectionID || f.saved.Revision != 1 || f.credential != "" {
		t.Fatal("update reused old key or lost revision")
	}
	path := personalConnections + "/" + connectionID
	f.saveErr = contract.ErrConnectionLimit
	request(user, "POST", personalConnections, personal, 429)
	f.saveErr = contract.ErrConflict
	request(user, "PUT", path, `{"revision":1,"templateId":"`+templateID+`","templateRev":2,"credential":"secret-canary"}`, 409)
	if f.saved.TemplateRev != 2 || f.saved.Revision != 1 || f.saved.ID != connectionID || f.actor != "user" || f.saved.Shared || audit.events[len(audit.events)-1].Action != "connection.update" {
		t.Fatal("personal update changed scope")
	}
	for _, tc := range []struct {
		err  error
		code int
	}{{contract.ErrConflict, 409}, {contract.ErrConnectionNotFound, 404}, {errors.New("secret-canary"), 503}, {nil, 200}} {
		f.err = tc.err
		request(user, "DELETE", path, `{"revision":2}`, tc.code)
		if f.actor != "user" || f.saved.Shared || f.saved.ID != connectionID || f.saved.Revision != 2 {
			t.Fatal("incorrect revoke scope")
		}
	}
	if audit.events[len(audit.events)-1].Action != "connection.revoke" {
		t.Fatal("revoke was not audited")
	}
	for _, e := range audit.events {
		raw, _ := json.Marshal(e)
		if e.ClusterID != "" || strings.Contains(string(raw), "secret-canary") {
			t.Fatal("unexpected audit metadata")
		}
	}
	for _, action := range []string{"connection.create", "connection.update", "connection.revoke"} {
		request(admin, "GET", aiAuditPath+"?action="+action, "", 200)
		if audit.filter.Action != action {
			t.Fatal("missing connection audit filter")
		}
	}
	before := f.writes
	stale := strings.Replace(personal, `"templateRev":2`, `"templateRev":1`, 1)
	request(user, "POST", personalConnections, stale, 409)
	request(user, "POST", personalConnections, strings.Replace(stale, templateID, "11389934-b51a-4bf1-a54a-d51cec124fca", 1), 404)
	svc.Router.GatewayOnly = true
	request(user, "POST", personalConnections, stale, 404)
	if strings.Contains(request(user, "GET", personalConnections, "", 200), templateID) {
		t.Fatal("direct template offered under gateway-only policy")
	}
	request(user, "POST", personalConnections, personal, 404)
	svc.Router.GatewayOnly = false
	if f.writes != before {
		t.Fatal("disabled template accepted")
	}
	f.err = errors.New("secret-canary")
	request(user, "GET", personalConnections, "", 503)
	f.err = nil
	audit.fail = "attempt"
	request(user, "POST", personalConnections, personal, 503)
	if f.writes != before {
		t.Fatal("unaudited write")
	}
	audit.fail = ""
	svc.Router = nil
	request(user, "GET", personalConnections, "", 503)
	request(user, "POST", personalConnections, personal, 503)
}
