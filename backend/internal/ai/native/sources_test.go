package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestNativeToolCatalog(t *testing.T) {
	c := new(Collector)
	var live []string
	for _, tool := range c.Tools() {
		if tool.ID == "events" && tool.Version == 1 && (tool.Collect != nil || slices.Contains(tool.Verbs, "list")) {
			t.Error("events v1 gained list access")
		}
		if tool.Collect != nil {
			id := tool.ID
			if id == "dependency-graph" {
				if slices.Contains(tool.Verbs, "list") != (tool.Version == 2) {
					t.Error("only graph v2 should list children")
				}
				id = fmt.Sprintf("%s/v%d", id, tool.Version)
			}
			live = append(live, id)
		}
	}
	slices.Sort(live)
	if !slices.Equal(live, []string{"backup", "change-history", "checks", "connectivity", "dependency-graph/v1", "dependency-graph/v2", "deployment-status", "events", "findings", "helm-summary", "logs", "metadata", "metrics", "network-policy", "resource-requests", "rollout", "volume"}) {
		t.Fatal(live)
	}
}

func TestNativeEvents(t *testing.T) {
	const target = "apps/v1/deployments/dev/web/d"
	now := time.Now().UTC().Truncate(time.Second)
	stamp := now.Add(-time.Minute)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/dev/deployments/web":
			fmt.Fprint(w, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web","namespace":"dev","uid":"d"}}`)
		case "/api/v1/namespaces/dev/events":
			q := r.URL.Query()
			if r.Method != "GET" || q.Get("fieldSelector") != "involvedObject.uid=d" || q.Get("limit") != "32" || q.Get("continue") != "" {
				t.Errorf("unbounded event read %v", r.URL)
			}
			fmt.Fprintf(w, `{"apiVersion":"v1","kind":"EventList","metadata":{"continue":"next"},"items":[
    {"metadata":{"namespace":"dev"},"involvedObject":{"apiVersion":"apps/v1","kind":"Deployment","name":"web","namespace":"dev","uid":"other"},"lastTimestamp":%q,"type":"Normal","reason":"WrongObject"},
    {"metadata":{"namespace":"dev"},"involvedObject":{"apiVersion":"apps/v1","kind":"Deployment","name":"web","namespace":"dev","uid":"d"},"lastTimestamp":%q,"type":"Warning","reason":"FailedCreate","message":"Bearer do-not-leak","count":2}
   ]}`, now.Format(time.RFC3339), stamp.Format(time.RFC3339))
		default:
			t.Errorf("unexpected path %v", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	_, src := sourcePod("event")
	s := src.Scope
	s.Since = now.Add(-2 * time.Minute)
	s.Tools = []string{"events"}
	s.Targets = []string{target}
	user := &auth.User{ID: s.ActorID, SessionID: s.SessionID, KubernetesUsername: "alice@example.org", KubernetesGroups: []string{"readers", "devs"}}
	changed := false
	c := Collector{Clients: &scopedEvidenceClients{t: t, remote: api.URL, schema: k8s.TargetSchema{ClusterID: s.ClusterID, Generation: s.Generation}}, Authorize: func(context.Context, contract.Scope, contract.ToolRef) (*auth.User, contract.Decision, error) {
		return user, contract.Decision{Allowed: !changed, Scope: s, Level: 1}, nil
	}}
	args := json.RawMessage(`{"target":"` + target + `"}`)
	out, err := c.Collect(t.Context(), s, "events", args)
	if err != nil || len(out) != 1 {
		t.Fatal(err)
	}
	e := out[0]
	if !e.Truncated || !e.Incomplete || !e.ObservedAt.Equal(stamp) || e.Verb != "list" || string(e.Sanitized) != `{"count":2,"reason":"FailedCreate","type":"Warning"}` {
		t.Fatalf("wrong summary %+v", e)
	}
	authz := c.Authorize
	c.Authorize = func(ctx context.Context, s contract.Scope, ref contract.ToolRef) (*auth.User, contract.Decision, error) {
		u, d, err := authz(ctx, s, ref)
		changed = true
		return u, d, err
	}
	if out, err := c.Collect(t.Context(), s, "events", args); err == nil || len(out) > 0 {
		t.Fatal("released revoked source")
	}
}

func TestNativeRollout(t *testing.T) {
	_, src := sourcePod("check")
	src.Target = "apps/v1/deployments/dev/web/d"
	src.Scope.Targets = []string{src.Target}
	src.Scope.Tools = []string{"rollout"}
	src.Scope.Until = time.Time{}
	tool := ai.Tool{ID: "rollout", Kind: "check", Field: "check", MaxBytes: 4096}
	for _, tc := range []struct {
		generation         int
		conditions, status string
	}{
		{1, "[]", "unknown"}, {2, "[]", "pass"}, {2, `[{"type":"Progressing","status":"False","reason":"ProgressDeadlineExceeded","message":"do-not-export"}]`, "fail"},
	} {
		root := new(unstructured.Unstructured)
		if err := root.UnmarshalJSON(fmt.Appendf(nil, `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"web","namespace":"dev","uid":"d","generation":2},"spec":{"replicas":1},"status":{"observedGeneration":%d,"replicas":1,"updatedReplicas":1,"availableReplicas":1,"conditions":%s}}`, tc.generation, tc.conditions)); err != nil {
			t.Fatal(err)
		}
		got, err := rolloutSource(root, src)
		if err != nil {
			t.Fatal(err)
		}
		e, err := ai.ProjectTool(contract.Decision{Allowed: true, Scope: src.Scope, Level: 1}, tool, got, 4096)
		if err != nil || e.Incomplete != (tc.status == "unknown") || !bytes.Equal(e.Sanitized, fmt.Appendf(nil, `{"name":"rollout","status":"%s"}`, tc.status)) {
			t.Fatal(string(e.Sanitized), err)
		}
	}
}
