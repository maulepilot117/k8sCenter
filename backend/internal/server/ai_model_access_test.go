package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
)

func TestModelChoiceAPI(t *testing.T) {
	const list = "/api/v1/ai/me/models"
	const access = "/api/v1/ai/admin/model-access"
	const defaults = "/api/v1/ai/me/default-model"
	const launch = "/api/v1/ai/investigations"
	db := modelChoiceDB(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	sql := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	svc, _ := aiFixture(t)
	svc.Store, svc.Audit = sql, sql
	svc.Router = &ai.Router{Store: sql, Policies: sql, Destinations: &ai.DestinationPolicy{}}
	svc.Agents = &ai.Registry{Store: sql, Tools: ai.NativeTools()}
	svc.Investigations = ai.NewInvestigations(svc, sql)
	srv, admin, user := aiAuditServer(t, svc)
	svc.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		for _, who := range []*auth.User{admin, user} {
			if who.ID == id && who.SessionID == sid {
				return who, time.Now().Add(time.Hour), nil
			}
		}
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	svc.Investigations.Session = svc.Session
	var duringCheck func()
	var checks int
	var checkErr error
	svc.Investigations.CheckProvider = func(_ context.Context, r ai.Route, _ []byte, _ ai.MetadataBinder) (*ai.Model, error) {
		checks++
		if duringCheck != nil {
			duringCheck()
		}
		return &ai.Model{ID: r.Model}, checkErr
	}
	request := func(who *auth.User, path string, body map[string]any, want int) map[string]any {
		t.Helper()
		method, raw := "GET", ""
		if body != nil {
			method = "PUT"
			if path == launch {
				method = "POST"
			}
			body["operationId"] = uuid.NewString()
			b, err := json.Marshal(body)
			must(err)
			raw = string(b)
		}
		result := aiRequest(t, srv, who, method, path, raw)
		if result.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, result.Code, result.Body, want)
		}
		if want != 200 {
			return nil
		}
		if result.Header().Get("Cache-Control") != "no-store" || strings.Contains(result.Body.String(), "credential-canary") {
			t.Fatal("unsafe response")
		}
		var v struct {
			Data map[string]any `json:"data"`
		}
		must(json.Unmarshal(result.Body.Bytes(), &v))
		return v.Data
	}
	if aiRequest(t, testServer(t), admin, "GET", list, "").Code != 404 {
		t.Fatal("disabled API accessible")
	}
	request(nil, list, nil, 401)
	if got := request(user, list, nil, 200); got["governed"] != false || len(got["models"].([]any)) != 0 {
		t.Fatal(got)
	}
	c, err := sql.SaveConnection(ctx, admin.ID, contract.Connection{Shared: true, AllowPersonal: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("credential-canary"))
	must(err)
	choice := map[string]any{"routeId": c.ID, "routeRev": c.Revision, "billing": "shared_credential", "dataScope": "chat", "model": "meta/model"}
	request(user, access, choice, 403)
	choice["model"] = "not a model"
	request(admin, access, choice, 400)
	choice["model"] = "meta/model"
	created := request(admin, access, choice, 200)
	audit, err := sql.ListAudit(ctx, contract.AuditFilter{OperationID: choice["operationId"].(string)})
	must(err)
	if len(audit) != 2 || audit[0].ActorID != admin.ID || audit[0].Tool != "model.access" || audit[0].Target != created["accessId"] || audit[0].Outcome != "success" || audit[1].Phase != "attempt" {
		t.Fatal("missing access audit")
	}
	if created["owned"] != true || created["endpoint"] != c.Endpoint || created["provider"] != c.Kind {
		t.Fatal(created)
	}
	if got := request(user, list, nil, 200); len(got["models"].([]any)) != 0 {
		t.Fatal("leaked private choice")
	}
	d := map[string]any{"revision": 0, "accessId": created["accessId"], "accessRev": 1, "audience": []string{user.ID}}
	request(user, defaults, d, 400)
	delete(d, "audience")
	request(user, defaults, d, 403)
	request(admin, access, choice, 409)
	choice["accessId"], choice["accessRev"], choice["audience"] = created["accessId"], 1, []string{user.ID, "other"}
	request(admin, access, choice, 200)
	request(admin, access, choice, 409)
	row := request(user, list, nil, 200)["models"].([]any)[0].(map[string]any)
	if row["audience"] != nil || row["owned"] != false || row["accessRev"] != float64(2) {
		t.Fatal(row)
	}
	request(user, defaults, d, 409)
	d["accessRev"] = 2
	checkErr = ai.ErrModelMetadata
	request(user, defaults, d, 503)
	if got := request(user, list, nil, 200); got["defaultRevision"] != float64(0) {
		t.Fatal("failed check changed default")
	}
	checkErr = nil
	request(user, defaults, d, 200)
	request(user, defaults, d, 409)
	start := map[string]any{"accessId": created["accessId"], "accessRev": 2, "defaultRevision": 1, "intent": "chat", "message": "Explain deployment status"}
	d["revision"] = 1
	request(user, defaults, d, 200)
	before := checks
	request(user, launch, start, 409)
	if checks != before {
		t.Fatal("stale tab reached provider")
	}
	start["defaultRevision"] = 2
	// A second tab can switch defaults while provider metadata is in flight.
	duringCheck = func() {
		_, err := sql.SetDefaultModel(ctx, user.ID, "local", contract.ModelDefault{Revision: 2, AccessID: created["accessId"].(string), AccessRev: 2})
		must(err)
	}
	request(user, launch, start, 409)
	duringCheck = nil
	start["defaultRevision"] = 3
	request(user, launch, start, 200)
	choice["accessRev"], choice["billing"] = 2, "personal_key"
	request(admin, access, choice, 200)
	got := request(user, list, nil, 200)
	if got["defaultAccessId"] != nil || got["defaultRevision"] != float64(3) || got["models"].([]any)[0].(map[string]any)["needsKey"] != true {
		t.Fatal(got)
	}
	foreign, err := sql.SaveConnection(ctx, admin.ID, contract.Connection{TemplateID: c.ID, TemplateRev: c.Revision}, []byte("admin-key"))
	must(err)
	d["revision"], d["accessRev"], d["routeId"], d["routeRev"] = 3, 3, foreign.ID, foreign.Revision
	request(user, defaults, d, 403)
	mine, err := sql.SaveConnection(ctx, user.ID, contract.Connection{TemplateID: c.ID, TemplateRev: c.Revision}, []byte("my-key"))
	must(err)
	d["routeId"], d["routeRev"] = mine.ID, mine.Revision
	request(user, defaults, d, 200)
	audit, err = sql.ListAudit(ctx, contract.AuditFilter{OperationID: d["operationId"].(string)})
	must(err)
	if len(audit) != 2 || audit[0].ActorID != user.ID || audit[0].Tool != "model.default" || audit[0].Target != created["accessId"] || audit[0].Outcome != "success" {
		t.Fatal("missing default audit")
	}
	before = checks
	got = request(user, list, nil, 200)
	if got["defaultAccessId"] != created["accessId"] || got["models"].([]any)[0].(map[string]any)["routeId"] != c.ID || checks != before {
		t.Fatal(got)
	}
	if a, rev, err := sql.DefaultModel(ctx, user.ID, "local"); err != nil || a.RouteID != mine.ID || rev != 4 {
		t.Fatal("wrong payer", err)
	}
	p, err := sql.Policies(ctx, "local")
	must(err)
	must(sql.PutPolicies(ctx, admin.ID, p))
	got = request(user, list, nil, 200)
	if got["governed"] != true || got["defaultAccessId"] != nil || len(got["models"].([]any)) != 0 {
		t.Fatal("governed choices visible", got)
	}
	d["revision"] = 4
	request(user, defaults, d, 403)
	choice["accessRev"] = 3
	request(admin, access, choice, 403)
}
