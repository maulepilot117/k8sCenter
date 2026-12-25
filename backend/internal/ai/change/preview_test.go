package change

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	authv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktest "k8s.io/client-go/testing"
)

type previewClients struct {
	dyn    dynamic.Interface
	typed  kubernetes.Interface
	target *k8s.TargetSchema
}

func (c previewClients) DynamicClientForCluster(_ context.Context, id, name string, g []string) (dynamic.Interface, error) {
	if id != "staging" || name != "alice" || len(g) != 1 || g[0] != "team" {
		return nil, contract.ErrDispatchDenied
	}
	return c.dyn, nil
}
func (c previewClients) ClientForCluster(_ context.Context, id, name string, g []string) (kubernetes.Interface, error) {
	if _, err := c.DynamicClientForCluster(nil, id, name, g); err != nil {
		return nil, err
	}
	return c.typed, nil
}
func (c previewClients) TargetSchemaFor(_ context.Context, id, name string, g []string) (*k8s.TargetSchema, error) {
	if _, err := c.DynamicClientForCluster(nil, id, name, g); err != nil {
		return nil, err
	}
	return c.target, nil
}

func TestAIPreviewAdmission(t *testing.T) {
	c, dep, svc := constraintExample(t)
	ctx := auth.ContextWithUser(t.Context(), &auth.User{ID: "human", SessionID: "session", KubernetesUsername: "alice", KubernetesGroups: []string{"team"}})
	const root = "apps/v1/deployments/team/web/"
	const service = "core/v1/services/team/entry/absent"
	q := contract.Scope{ActorID: "human", SessionID: "session", ClusterID: "staging", Generation: "gen", BindingID: uuid.NewString(), PolicyRev: 3, AgentID: "deployment", AgentRev: 1, Namespaces: []string{"team"}, Targets: []string{root + "absent", service}, ExpiresAt: time.Now().Add(time.Hour)}
	s := Scope{Decision: contract.Decision{Allowed: true, Level: 3, Scope: q}, Constraints: c, GrantID: uuid.NewString(), OperationID: uuid.NewString()}
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, obj := range []*unstructured.Unstructured{dep, svc} {
		mapper.Add(obj.GroupVersionKind(), meta.RESTScopeNamespace)
	}
	allowed := true
	typed := fake.NewClientset()
	typed.PrependReactor("create", "selfsubjectaccessreviews", func(a ktest.Action) (bool, runtime.Object, error) {
		return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: allowed, Denied: !allowed}}, nil
	})
	writes, denied, creates, updates := 0, 0, 0, 0
	live, inject, owned := false, false, false
	var denyReplicaSet atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" {
			if strings.HasSuffix(r.URL.Path, "/replicasets/rs") {
				if denyReplicaSet.Load() {
					w.WriteHeader(http.StatusForbidden)
					io.WriteString(w, `{"kind":"Status","apiVersion":"v1","reason":"Forbidden","code":403}`)
					return
				}
				io.WriteString(w, `{"kind":"ReplicaSet","apiVersion":"apps/v1","metadata":{"name":"rs","namespace":"team","uid":"rs1","ownerReferences":[{"apiVersion":"apps/v1","kind":"Deployment","name":"web","uid":"uid1","controller":true}]}}`)
				return
			}
			if live && strings.HasSuffix(r.URL.Path, "/deployments/web") {
				obj := dep.DeepCopy()
				obj.SetUID("uid1")
				obj.SetResourceVersion("v12")
				if owned {
					obj.SetFinalizers([]string{"example.com/lock"})
				}
				_ = unstructured.SetNestedField(obj.Object, int64(1), "spec", "replicas")
				_ = json.NewEncoder(w).Encode(obj)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"kind":"Status","apiVersion":"v1","reason":"NotFound","code":404}`)
			return
		}
		if r.URL.Query().Get("dryRun") != "All" || r.URL.Query().Get("fieldValidation") != "Strict" || r.URL.Query().Has("force") {
			writes++
			w.WriteHeader(400)
			return
		}
		var obj unstructured.Unstructured
		if json.NewDecoder(r.Body).Decode(&obj) != nil {
			w.WriteHeader(400)
			return
		}
		switch r.Method {
		case "POST":
			creates++
			if obj.GetKind() == "Service" {
				ip := "10.0.0.1"
				if creates > 2 {
					ip = "10.0.0.2"
				}
				_ = unstructured.SetNestedField(obj.Object, ip, "spec", "clusterIP")
				_ = unstructured.SetNestedStringSlice(obj.Object, []string{ip}, "spec", "clusterIPs")
			}
		case "PUT":
			if obj.GetResourceVersion() != "v12" || obj.GetUID() != "uid1" {
				t.Error("unpinned PUT")
			}
			updates++
		default:
			writes++
		}
		if inject {
			ps := obj.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
			ps["containers"] = append(ps["containers"].([]any), map[string]any{"name": "injected", "image": "forbidden"})
		}
		_ = json.NewEncoder(w).Encode(&obj)
	}))
	defer server.Close()
	dyn, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	target := &k8s.TargetSchema{ClusterID: "staging", Generation: "gen", Mapper: mapper}
	p := Planner{Clients: previewClients{dyn, typed, target}}
	raw := func(objects ...*unstructured.Unstructured) []byte {
		var parts []string
		for _, o := range objects {
			b, err := json.Marshal(o)
			if err != nil {
				t.Fatal(err)
			}
			parts = append(parts, string(b))
		}
		return []byte(strings.Join(parts, "\n---\n"))
	}
	pair := raw(dep, svc)
	created, err := p.Preview(ctx, s, pair)
	if err != nil || len(created.Items) != 2 || !created.ApprovalEligible || creates != 2 || created.ExpiresAt.Sub(created.CreatedAt) != 5*time.Minute {
		t.Fatalf("create preview: %v, %d creates", err, creates)
	}
	expectedAbsence := created.Items[0].ExpectedAbsence && created.Items[1].ExpectedAbsence
	retry, err := p.Preview(ctx, s, pair)
	if err != nil || retry.Digest != created.Digest || string(retry.Items[1].DryRun) == string(created.Items[1].DryRun) {
		t.Fatal("a dry-run allocation changed retry identity", err)
	}
	if created.Items[0].OperationID == created.Items[1].OperationID {
		t.Fatal("expected distinct operation IDs")
	}
	live = true
	if _, err = p.Preview(ctx, s, raw(dep)); err == nil {
		t.Fatal("expected absence replaced by update")
	}
	s.Decision.Scope.Targets = []string{root + "uid1", service}
	updated, err := p.Preview(ctx, s, raw(dep))
	if err != nil || len(updated.Items) != 1 {
		t.Fatalf("update: %v", err)
	}
	item := updated.Items[0]
	versionPinned := updates == 1 && item.ResourceVersion == "v12" && item.UID == "uid1" && item.Verb == "update" && strings.Contains(string(item.Diff), "replicas")
	graph := s
	graph.Decision.Scope.Tools = []string{"dependency-graph"}
	graph.Decision.Scope.Fields = []string{"graph"}
	graph.Decision.Scope.Targets = []string{root + "uid1", "apps/v1/replicasets/team/rs/rs1"}
	withGraph, err := p.Preview(ctx, graph, raw(dep))
	if err != nil || !strings.Contains(strings.Join(withGraph.Observations, " "), "Verified controller links: 1") {
		t.Fatalf("missing verified dependency: %v %v", withGraph.Observations, err)
	}
	denyReplicaSet.Store(true)
	rechecked, err := p.Preview(ctx, graph, raw(dep))
	if err != nil || len(rechecked.Items) != 1 || !reflect.DeepEqual(rechecked.Items[0].ForComparison(), withGraph.Items[0].ForComparison()) ||
		!strings.Contains(strings.Join(rechecked.Observations, " "), "Some reads were denied.") {
		t.Fatalf("expected unchanged Deployment and denied ReplicaSet read: %v %v", rechecked.Observations, err)
	}
	if rechecked.Digest == withGraph.Digest {
		t.Fatal("revoking dependency access left the preview digest unchanged")
	}
	inject = true
	if _, err = p.Preview(ctx, s, raw(dep)); err != nil {
		denied++
	}
	inject = false
	for _, edit := range [][2]string{
		{`"image":"example/web:1"`, `"image":"example/web:1","envFrom":[{"secretRef":{"name":"private"}}]`},
		{"ClusterIP", "NodePort"}, {"runner", "admin"}, {`"app.kubernetes.io/name":"web"`, `"app.kubernetes.io/name":"*"`}, {`"replicas":2`, `"replicas":100`},
	} {
		if _, err = p.Preview(ctx, s, []byte(strings.Replace(string(pair), edit[0], edit[1], 1))); err != nil {
			denied++
		}
	}
	if !(writes == 0 && denied == 6 && expectedAbsence && versionPinned) {
		t.Fatalf("writes=%d denied=%d absence=%v pinned=%v", writes, denied, expectedAbsence, versionPinned)
	}
	owned = true
	if _, err = p.Preview(ctx, s, raw(dep)); err == nil {
		t.Fatal("unmanaged ownership allowed")
	}
	owned = false
	allowed = false
	count := updates
	advisory, err := p.Preview(ctx, s, raw(dep))
	if err != nil || !advisory.Advisory || advisory.ApprovalEligible || updates != count || len(advisory.Items[0].DryRun) > 0 {
		t.Fatalf("advisory: %v", err)
	}
	for _, bad := range [][]byte{nil, raw(svc), raw(dep, dep), raw(dep, svc, svc), []byte(strings.Repeat(" ", (1<<20)+1)), []byte(strings.Replace(string(pair), `"replicas":2`, `"replicas":3,"replicas":2`, 1))} {
		if _, err = p.Preview(ctx, s, bad); err == nil {
			t.Error("accepted invalid input")
		}
	}
	target.Generation = "replaced"
	if _, err = p.Preview(ctx, s, raw(dep)); err == nil {
		t.Error("accepted stale registration")
	}
}
