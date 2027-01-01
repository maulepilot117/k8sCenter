package preferences

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestCompactListPreconditions(t *testing.T) {
	for _, path := range []string{"/preferences/views?compact=true", "/preferences/pins?compact=true", "/preferences/pins?compact=true&projection=pin-v1"} {
		req := endpoint{http.MethodGet, path, ""}
		if got := do(t, &Handler{}, nil, "local", req); got.Code != http.StatusUnauthorized {
			t.Errorf("%s: anonymous status = %d", path, got.Code)
		}
		if got := do(t, &Handler{}, testUser(t), "local", req); got.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: no database status = %d", path, got.Code)
		}
	}
}

func TestCompactListMatchesOwnedRecords(t *testing.T) {
	h := &Handler{Store: testStore(t)}
	alice, bob := testUser(t), testUser(t)
	create := func(u *auth.User, path, cluster, name string, config json.RawMessage) {
		t.Helper()
		body := string(mustJSON(t, CreateRequest{Name: name, Config: config}))
		got := do(t, h, u, cluster, endpoint{http.MethodPost, "/preferences/" + path, body})
		if got.Code != http.StatusCreated {
			t.Fatal(got.Body.String())
		}
	}
	for _, u := range []*auth.User{alice, bob} {
		create(u, "views", "local", "API", savedViewJSON(t, map[string]any{"namespace": "prod", "search": "api"}))
		create(u, "pins", "local", "API", pinJSON(t, nil))
	}
	create(alice, "views", "remote", "API", savedViewJSON(t, nil))
	create(alice, "views", "local", "deploy", savedViewJSON(t, map[string]any{"resourceKind": "deployments"}))

	list := func(path string, count int) []map[string]any {
		t.Helper()
		got := do(t, h, alice, "local", endpoint{http.MethodGet, "/preferences/" + path, ""})
		var resp struct {
			Data     []map[string]any
			Metadata *struct{ Total int }
		}
		if err := json.Unmarshal(got.Body.Bytes(), &resp); err != nil || got.Code != http.StatusOK ||
			resp.Data == nil || len(resp.Data) != count || (count > 0 && (resp.Metadata == nil || resp.Metadata.Total != count)) {
			t.Fatalf("%s: expected %d records, got %s", path, count, got.Body.String())
		}
		return resp.Data
	}
	for path, count := range map[string]int{"views": 3, "pins": 1} {
		full := list(path, count)
		compact := list(path+"?compact=true&ownerId="+bob.ID, count)
		for _, row := range full {
			for _, key := range []string{"kind", "schemaVersion", "createdAt", "updatedAt"} {
				if row[key] == nil {
					t.Fatalf("default %s response missing %s", path, key)
				}
				delete(row, key)
			}
		}
		if !reflect.DeepEqual(full, compact) {
			t.Fatalf("%s: compact response changed order, identity, revision or config: %v vs %v", path, full, compact)
		}
	}
	create(alice, "pins", "remote", "API", pinJSON(t, map[string]any{"uid": "new-uid"}))
	const targets = "pins?compact=true&projection=pin-v1"
	got := list(targets+"&ownerId="+bob.ID, 2)
	want := list("pins?compact=true", 2)
	for _, item := range want {
		delete(item, "name")
		delete(item, "revision")
		config := item["config"].(map[string]any)
		for _, field := range []string{"group", "version"} {
			delete(config, field)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("targets changed order, owner, UID or link: %v vs %v", got, want)
	}
	list(targets+"&resourceKind=nodes", 0)
	if !reflect.DeepEqual(list("views?compact=true&projection=pin-v1", 3), list("views?compact=true", 3)) {
		t.Fatal("pin projection changed saved views")
	}
	pods := list("views?compact=true&resourceKind=pods", 2)
	if pods[0]["clusterId"] != "remote" || pods[1]["clusterId"] != "local" {
		t.Fatalf("expected both clusters in recency order, got %v", pods)
	}
	list("views?compact=true&resourceKind=nodes", 0)
}
