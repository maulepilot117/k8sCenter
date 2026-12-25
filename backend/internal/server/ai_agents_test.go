package server

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
)

type agentAPIStore struct {
	rows map[string][]contract.AgentRevision
	*aiMemoryStore
	ai.ConnectionStore
	receipts map[string]struct {
		fp     [32]byte
		count  int
		strict bool
	}
}

func (m *agentAPIStore) Agent(_ context.Context, id string, rev int64) (contract.AgentRevision, error) {
	rows := m.rows[id]
	if rev == 0 {
		rev = int64(len(rows))
	}
	if rev < 1 || rev > int64(len(rows)) {
		return contract.AgentRevision{}, contract.ErrAgentNotFound
	}
	return rows[rev-1], nil
}
func (m *agentAPIStore) Agents(_ context.Context, id string, _ int, _ int64) ([]contract.AgentRevision, error) {
	if id == "" {
		return m.rows["general"], nil
	}
	return m.rows[id], nil
}
func (m *agentAPIStore) SaveAgent(_ context.Context, a contract.AgentRevision, expected int64, _ contract.Scope) (contract.AgentRevision, error) {
	if int64(len(m.rows[a.ID])) != expected {
		return contract.AgentRevision{}, contract.ErrConflict
	}
	m.rows[a.ID] = append(m.rows[a.ID], a)
	return a, nil
}

func (m *agentAPIStore) Connection(_ context.Context, _ string, id string, rev int64) (contract.Connection, error) {
	return contract.Connection{ID: id, Revision: rev, Shared: true, Kind: "litellm", Endpoint: "https://gateway.example", HasCredential: true}, nil
}
func (m *agentAPIStore) AgentModel(context.Context, string, int64, string, bool) (bool, error) {
	return true, nil
}
func (m *agentAPIStore) ClaimAgentTest(_ context.Context, actor, id string, fp [32]byte) (int, bool, bool, error) {
	prior, ok := m.receipts[actor+id]
	if ok {
		if prior.fp != fp || prior.count < 0 {
			return 0, false, false, contract.ErrConflict
		}
		return prior.count, prior.strict, true, nil
	}
	prior.fp, prior.count = fp, -1
	m.receipts[actor+id] = prior
	return 0, false, false, nil
}
func (m *agentAPIStore) CompleteAgentTest(_ context.Context, actor, id string, fp [32]byte, n int, strict bool) error {
	prior := m.receipts[actor+id]
	if prior.fp != fp || prior.count != -1 {
		return contract.ErrConflict
	}
	prior.count, prior.strict = n, strict
	m.receipts[actor+id] = prior
	return nil
}

type publicationStore struct {
	ai.AgentStore
	ids    []string
	active []contract.AgentRevision
}

func (m *publicationStore) ActiveAgents(_ context.Context, ids []string) ([]contract.AgentRevision, error) {
	m.ids = append(m.ids, ids...)
	return m.active, nil
}

func TestAgentCatalogPublications(t *testing.T) {
	store := &publicationStore{active: []contract.AgentRevision{
		{ID: "current", Revision: 2, ActiveRev: 2, State: "published"},
		{ID: "republished", Revision: 4, ActiveRev: 4, State: "published"},
		{ID: "disabled", Revision: 2, ActiveRev: 0, State: "published"},
	}}
	rows, err := agentCatalog(t.Context(), store, []contract.AgentRevision{
		{ID: "current", Revision: 3, ActiveRev: 2, State: "draft"},
		{ID: "republished", Revision: 3, ActiveRev: 2, State: "draft"},
		{ID: "disabled", Revision: 3, ActiveRev: 2, State: "draft"},
		{ID: "new", Revision: 1, State: "draft"},
		{ID: "sre", Revision: 1, ActiveRev: 1, State: "published"},
	})
	if err != nil || !slices.Equal(store.ids, []string{"current", "republished", "disabled"}) {
		t.Fatalf("requested publications %v: %v", store.ids, err)
	}
	if len(rows) != 5 || rows[0].Revision != 3 || rows[0].Publication == nil || rows[0].Publication.Revision != 2 {
		t.Fatalf("missing head or publication: %+v", rows)
	}
	for _, row := range rows[1:] {
		if row.Publication != nil {
			t.Errorf("unexpected publication for %s", row.ID)
		}
	}
}

func TestAIAgentAdministration(t *testing.T) {
	svc, clients := aiFixture(t)
	seed, _ := contract.BuiltinAgent("general")
	store := &agentAPIStore{rows: map[string][]contract.AgentRevision{"general": {seed}}}
	store.receipts = make(map[string]struct {
		fp     [32]byte
		count  int
		strict bool
	})
	store.aiMemoryStore = svc.Store.(*aiMemoryStore)
	svc.Store = store
	svc.Router = &ai.Router{Store: store, Policies: store, Destinations: &ai.DestinationPolicy{}}
	svc.Agents = &ai.Registry{Store: store, Tools: ai.NativeTools(), Validate: func(context.Context, ai.AgentRevision) (contract.Scope, error) { return contract.Scope{}, nil }}
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	user := &auth.User{ID: "user", Username: "user", Provider: "local", SessionID: "user-session"}
	admin := &auth.User{ID: "admin", Username: "admin", Provider: "local", SessionID: "admin-session", KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}, Roles: []string{"admin"}}
	const path = "/api/v1/ai/admin/"
	check := func(u *auth.User, method, suffix, body string, want int) string {
		t.Helper()
		rec := aiRequest(t, srv, u, method, path+suffix, body)
		if rec.Code != want {
			t.Fatalf("%s %s = %d, want %d %s", method, suffix, rec.Code, want, rec.Body.String())
		}
		return rec.Body.String()
	}
	for _, suffix := range []string{"agents", "agents/general/revisions", "agents/general/revisions/1", "tools", "tools/events/revisions", "tools/events/revisions/1", "tools/events/revisions/2"} {
		check(user, "GET", suffix, "", 403)
		check(admin, "GET", suffix, "", 200)
	}
	check(admin, "GET", "tools/events/revisions/3", "", 404)
	check(admin, "GET", "agents/general/revisions/0", "", 400)
	check(admin, "GET", "agents?limit=101", "", 400)
	id := uuid.NewString()
	base := "agents/" + id + "/"
	c := contract.AgentConfig{Name: "Payments", Description: "Review", Instructions: "Explain status", ClusterID: "local", BindingID: "binding", Namespaces: []string{"dev"}, Groups: []string{"ops"}, RouteID: uuid.NewString(), RouteRev: 1, Model: "review", Fields: []string{"status"}, Profile: "balanced", MaxLevel: 1, MaxCalls: 6, MaxSeconds: 120, MaxBytes: 4096}
	body := func(rev int, opt map[string]any) string {
		opt["operationId"] = uuid.NewString()
		opt["expectedRev"] = rev
		b, _ := json.Marshal(opt)
		return string(b)
	}
	draft := body(0, map[string]any{"config": c})
	check(user, "POST", base+"draft", draft, 403)
	check(admin, "POST", base+"draft", strings.Replace(draft, "{", `{"publisherId":"other",`, 1), 400)
	check(admin, "POST", base+"test", draft, 200)
	check(admin, "POST", base+"test", strings.Replace(draft, "{", `{"live":true,`, 1), 409)
	if len(clients.dyn.Actions()) != 0 || len(store.rows[id]) != 0 {
		t.Fatal("synthetic test changed state")
	}
	store.p.Revision = 1
	store.p.Grants = []contract.ExportGrant{{ID: uuid.NewString(), RouteID: c.RouteID, RouteRev: 1, Model: c.Model, AgentID: id, AgentRev: 1,
		Rules: []contract.Policy{{Effect: "allow", Groups: c.Groups, Profile: c.Profile, Namespaces: c.Namespaces, Targets: []string{"core/v1/pods/dev/api/uid1"}, Fields: c.Fields, ExpiresAt: time.Now().Add(time.Hour)}}}}
	live := body(0, map[string]any{"config": c, "live": true})
	check(admin, "POST", base+"test", live, 200)
	replay := check(admin, "POST", base+"test", live, 200)
	if !strings.Contains(replay, `"checkedTargets":1`) || len(clients.dyn.Actions()) != 1 {
		t.Fatal("preview retry repeated or lost target reads", replay)
	}
	check(admin, "POST", base+"test", strings.Replace(live, "Payments", "Changed", 1), 409)
	draft = body(0, map[string]any{"config": c})
	check(admin, "POST", base+"draft", draft, 200)
	check(admin, "POST", base+"publish", draft, 409)
	check(admin, "POST", base+"publish", body(1, map[string]any{"config": c}), 200)
	check(admin, "POST", base+"disable", body(2, map[string]any{}), 200)
	check(admin, "POST", base+"rollback", body(3, map[string]any{"sourceRev": 2}), 200)
	check(admin, "POST", "agents/"+uuid.NewString()+"/clone", body(0, map[string]any{"sourceId": id, "sourceRev": 4}), 200)
	if got := store.rows[id][3]; got.PublisherID != "admin" || got.DisableEpoch != 1 || got.SourceRev != 2 {
		t.Fatal(got)
	}

	// Built-ins are installation-wide. A draft cloned from one can receive
	// its first cluster binding, then follows the same rules as other drafts.
	clone := "agents/" + uuid.NewString() + "/"
	check(admin, "POST", clone+"clone", body(0, map[string]any{"sourceId": "general", "sourceRev": 1}), 200)
	check(admin, "POST", clone+"draft", body(1, map[string]any{"config": c}), 200)
	check(admin, "POST", "agents/general/disable", body(1, map[string]any{}), 200)
	check(admin, "POST", "agents/general/rollback", body(2, map[string]any{"sourceRev": 1}), 200)

	var revisions []int64
	for _, e := range svc.Audit.(*aiAuditFixture).events {
		if e.Phase == "outcome" && e.Outcome == "success" && e.Action != "agent.test" {
			revisions = append(revisions, e.AgentRev)
		}
	}
	if !slices.Equal(revisions, []int64{1, 2, 3, 4, 1, 1, 2, 2, 3}) {
		t.Errorf("audit revisions for successful mutations = %v", revisions)
	}

	other := c
	other.ClusterID = strings.Repeat("a", 32)
	other.BindingID = uuid.NewString()
	for _, op := range []string{"disable", "clone", "draft", "publish", "rollback"} {
		t.Run("wrong cluster/"+op, func(t *testing.T) {
			foreign := uuid.NewString()
			store.rows[foreign] = []contract.AgentRevision{{ID: foreign, Revision: 1, ActiveRev: 1, State: "published", Config: other}}
			target, expected, params := foreign, 1, map[string]any{}
			switch op {
			case "clone":
				target, expected = uuid.NewString(), 0
				params["sourceId"], params["sourceRev"] = foreign, 1
			case "draft", "publish":
				params["config"] = c
			case "rollback":
				params["sourceRev"] = 1
			}
			rec := aiRequest(t, srv, admin, "POST", path+"agents/"+target+"/"+op, body(expected, params))
			if rec.Code != 403 || len(store.rows[target]) != expected {
				t.Errorf("status = %d, revisions = %d", rec.Code, len(store.rows[target]))
			}
		})
	}
}
