package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
)

type agentAPIStore struct {
	rows map[string][]contract.AgentRevision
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
func (m *agentAPIStore) SaveAgent(_ context.Context, a contract.AgentRevision, expected int64) (contract.AgentRevision, error) {
	if int64(len(m.rows[a.ID])) != expected {
		return contract.AgentRevision{}, contract.ErrConflict
	}
	m.rows[a.ID] = append(m.rows[a.ID], a)
	return a, nil
}

func TestAIAgentAdministration(t *testing.T) {
	svc, clients := aiFixture(t)
	seed, _ := contract.BuiltinAgent("general")
	store := &agentAPIStore{rows: map[string][]contract.AgentRevision{"general": {seed}}}
	svc.Agents = &ai.Registry{Store: store, Tools: ai.NativeTools(), Validate: func(context.Context, ai.AgentRevision) error { return nil }}
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	user := &auth.User{ID: "user", Username: "user", Provider: "local", SessionID: "user-session"}
	admin := &auth.User{ID: "admin", Username: "admin", Provider: "local", SessionID: "admin-session", KubernetesUsername: "alice", Roles: []string{"admin"}}
	const path = "/api/v1/ai/admin/"
	check := func(u *auth.User, method, suffix, body string, want int) string {
		t.Helper()
		rec := aiRequest(t, srv, u, method, path+suffix, body)
		if rec.Code != want {
			t.Fatalf("%s %s = %d, want %d %s", method, suffix, rec.Code, want, rec.Body.String())
		}
		return rec.Body.String()
	}
	for _, suffix := range []string{"agents", "agents/general/revisions", "agents/general/revisions/1", "tools", "tools/events/revisions", "tools/events/revisions/1"} {
		check(user, "GET", suffix, "", 403)
		check(admin, "GET", suffix, "", 200)
	}
	check(admin, "GET", "tools/events/revisions/2", "", 404)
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
	if len(clients.dyn.Actions()) != 0 || len(store.rows[id]) != 0 {
		t.Fatal("synthetic test changed state")
	}
	check(admin, "POST", base+"draft", draft, 200)
	check(admin, "POST", base+"publish", draft, 409)
	check(admin, "POST", base+"publish", body(1, map[string]any{"config": c}), 200)
	check(admin, "POST", base+"disable", body(2, map[string]any{}), 200)
	check(admin, "POST", base+"rollback", body(3, map[string]any{"sourceRev": 2}), 200)
	check(admin, "POST", "agents/"+uuid.NewString()+"/clone", body(0, map[string]any{"sourceId": id, "sourceRev": 4}), 200)
	if got := store.rows[id][3]; got.PublisherID != "admin" || got.DisableEpoch != 1 || got.SourceRev != 2 {
		t.Fatal(got)
	}
}
