package native

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestGraphSource(t *testing.T) {
	const (
		deployment = "apps/v1/deployments/dev/web/d"
		replicaSet = "apps/v1/replicasets/dev/web-rs/r"
		pod        = "core/v1/pods/dev/web-pod/p"
	)
	obj := func(raw string) *unstructured.Unstructured {
		t.Helper()
		u := new(unstructured.Unstructured)
		if err := u.UnmarshalJSON([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		return u
	}
	root := obj(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web","uid":"d"},"status":{"readyReplicas":1}}`)
	rs := obj(`{"apiVersion":"apps/v1","kind":"ReplicaSet","metadata":{"namespace":"dev","name":"web-rs","uid":"r","ownerReferences":[{"apiVersion":"apps/v1","kind":"Deployment","name":"web","uid":"d","controller":true}]}}`)
	child := obj(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"dev","name":"web-pod","uid":"p","ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"web-rs","uid":"r","controller":true}]},"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","message":"secret instruction"}]}}`)
	wrongOwner := child.DeepCopy()
	refs := wrongOwner.GetOwnerReferences()
	refs[0].UID = "another"
	wrongOwner.SetOwnerReferences(refs)
	stale := child.DeepCopy()
	stale.SetUID("stale")
	orphan := rs.DeepCopy()
	orphan.SetOwnerReferences(nil)
	for _, tc := range []struct {
		name         string
		rs, pod      *unstructured.Unstructured
		nodes        int
		rule, status string
	}{
		{"chain", rs, child, 3, "PendingPod", "fail"},
		{"forbidden", rs, nil, 2, "CrashLoopBackOff", "unknown"},
		{"recreated", rs, stale, 2, "CrashLoopBackOff", "unknown"},
		{"other owner", rs, wrongOwner, 2, "CrashLoopBackOff", "unknown"},
		{"orphan", orphan, child, 1, "CrashLoopBackOff", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dyn := fake.NewSimpleDynamicClient(runtime.NewScheme(), tc.rs)
			if tc.pod == nil {
				dyn.PrependReactor("get", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "web-pod", fmt.Errorf("denied bytes"))
				})
			} else if err := dyn.Tracker().Add(tc.pod); err != nil {
				t.Fatal(err)
			}
			src := ai.Source{Target: deployment, ObservedAt: time.Now(), Complete: true, Scope: contract.Scope{ClusterID: "remote", Targets: []string{deployment, pod, replicaSet, pod, "core/v1/pods/other/web-pod/p", "core/v1/secrets/dev/web/s"}}}
			for _, kind := range []string{"check", "graph"} {
				src.Kind = kind
				got, err := graphSource(t.Context(), dyn, root, src)
				if err != nil || got.Complete || got.Truncated || got.ObservedAt.Before(src.ObservedAt) {
					t.Fatalf("%s metadata complete=%t truncated=%t err=%v", kind, got.Complete, got.Truncated, err)
				}
				want := map[string]any{"target": deployment, "nodeCount": tc.nodes, "edgeCount": tc.nodes - 1}
				if kind == "check" {
					want = map[string]any{"target": deployment, "name": tc.rule, "status": tc.status}
				}
				expected, _ := json.Marshal(want)
				if string(got.Raw) != string(expected) {
					t.Fatalf("%s: got %s want %s", kind, got.Raw, expected)
				}
				if len(dyn.Actions()) != 2 {
					t.Fatal("unexpected number of reads")
				}
				for _, a := range dyn.Actions() {
					if a.GetVerb() != "get" || a.GetNamespace() != "dev" || (a.GetResource().Resource != "pods" && a.GetResource().Resource != "replicasets") {
						t.Fatalf("unexpected action %v", a)
					}
				}
				dyn.ClearActions()
			}
		})
	}
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme())
	got, err := graphSource(t.Context(), dyn, child, ai.Source{Target: pod, Kind: "check", Complete: true})
	if err != nil || !got.Complete || len(dyn.Actions()) != 0 || string(got.Raw) != `{"name":"PendingPod","status":"fail","target":"core/v1/pods/dev/web-pod/p"}` {
		t.Fatalf("root pod: %s %v", got.Raw, err)
	}
	dyn = fake.NewSimpleDynamicClient(runtime.NewScheme(), rs)
	src := ai.Source{Target: pod, Kind: "graph", Complete: true, Scope: contract.Scope{Targets: []string{pod, "apps/v1/replicasets/dev/other/r", replicaSet}}}
	got, err = graphSource(t.Context(), dyn, child, src)
	if err != nil || got.Complete || len(dyn.Actions()) != 1 || string(got.Raw) != `{"edgeCount":1,"nodeCount":2,"target":"core/v1/pods/dev/web-pod/p"}` {
		t.Fatalf("pod owner graph: %s %v", got.Raw, err)
	}
	for _, tc := range []struct {
		ready  int64
		status string
	}{{0, "fail"}, {1, "unknown"}} {
		mismatch := root.DeepCopy()
		mismatch.Object["spec"] = map[string]any{"replicas": int64(2)}
		mismatch.Object["status"] = map[string]any{"readyReplicas": tc.ready}
		got, err = graphSource(t.Context(), dyn, mismatch, ai.Source{Target: deployment, Kind: "check", Complete: true})
		expected := fmt.Sprintf(`{"name":"ReplicaMismatch","status":"%s","target":"%s"}`, tc.status, deployment)
		if err != nil || got.Complete || string(got.Raw) != expected {
			t.Fatalf("replica mismatch: %s %v", got.Raw, err)
		}
	}
}

func TestGraphReadWindow(t *testing.T) {
	root := new(unstructured.Unstructured)
	root.SetKind("Deployment")
	root.SetNamespace("dev")
	for _, kind := range []string{"graph", "check"} {
		dyn := fake.NewSimpleDynamicClient(runtime.NewScheme())
		src := ai.Source{Kind: kind, Target: "apps/v1/deployments/dev/web/d", ObservedAt: time.Now()}
		src.Scope.Targets = []string{src.Target, "core/v1/pods/dev/web/p"}
		src.Scope.Until = src.ObservedAt.Add(20 * time.Millisecond)
		dyn.PrependReactor("get", "pods", func(a ktesting.Action) (bool, runtime.Object, error) {
			time.Sleep(time.Until(src.Scope.Until) + time.Millisecond)
			return true, nil, fmt.Errorf("unavailable")
		})
		if got, err := graphSource(t.Context(), dyn, root, src); err == nil || len(got.Raw) != 0 {
			t.Fatalf("%s included a late read", kind)
		}
		src.Scope.Since = src.ObservedAt.Add(time.Millisecond)
		src.Scope.Until = time.Time{}
		if _, err := graphSource(t.Context(), dyn, root, src); err == nil {
			t.Fatalf("%s included a stale root", kind)
		}
	}
}

func TestGraphReadLimit(t *testing.T) {
	root := new(unstructured.Unstructured)
	root.SetKind("Deployment")
	root.SetAPIVersion("apps/v1")
	root.SetNamespace("dev")
	root.SetName("web")
	root.SetUID("d")
	src := ai.Source{Target: "apps/v1/deployments/dev/web/d", Complete: true, ObservedAt: time.Now()}
	src.Scope.Targets = []string{src.Target}
	for i := 0; i < 12; i++ {
		src.Scope.Targets = append(src.Scope.Targets, fmt.Sprintf("apps/v1/replicasets/dev/rs-%d/r%d", i, i))
	}
	for _, kind := range []string{"graph", "check"} {
		dyn := fake.NewSimpleDynamicClient(runtime.NewScheme())
		src.Kind = kind
		got, err := graphSource(t.Context(), dyn, root, src)
		if err != nil || got.Complete || !got.Truncated || len(dyn.Actions()) != 8 {
			t.Fatalf("%s: complete=%t truncated=%t reads=%d err=%v", kind, got.Complete, got.Truncated, len(dyn.Actions()), err)
		}
	}
}
