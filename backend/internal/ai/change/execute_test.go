package change

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	apps "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authorization/v1"
	autoscaling "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktest "k8s.io/client-go/testing"
)

type approvalFixture struct {
	scope       Scope
	plan        Plan
	consumed    atomic.Bool
	revoked     atomic.Bool
	expired     bool
	op          contract.Operation
	receipts    map[uuid.UUID]*store.ChangeReceipt
	beforeApply func()
	afterRead   func()
}

func (f *approvalFixture) ApprovalPlan(context.Context, string, string, string, string) (Plan, error) {
	if f.expired {
		return Plan{}, contract.ErrConflict
	}
	return f.plan, nil
}
func (f *approvalFixture) ConsumeApproval(_ context.Context, p Plan, id uuid.UUID) error {
	if !f.consumed.CompareAndSwap(false, true) {
		return contract.ErrConflict
	}
	f.op = contract.Operation{ID: id.String(), PlanID: p.ID, ClusterID: p.Scope.ClusterID, Generation: p.Scope.Generation}
	for _, v := range p.Items {
		f.op.Items = append(f.op.Items, contract.OperationItem{OperationID: v.OperationID, Status: "pending"})
	}
	return nil
}
func (f *approvalFixture) SetApprovalItem(_ context.Context, id uuid.UUID, v contract.OperationItem) error {
	for i, old := range f.op.Items {
		if old.OperationID == v.OperationID && id.String() == f.op.ID {
			f.op.Items[i] = v
			if v.Status != "running" && v.Status != "succeeded" {
				for j := i + 1; j < len(f.op.Items); j++ {
					f.op.Items[j].Status = "skipped"
				}
			}
			return nil
		}
	}
	return contract.ErrConflict
}
func (f *approvalFixture) ApprovalOperation(context.Context, string, string, string) (contract.Operation, error) {
	op := f.op
	op.Items = slices.Clone(op.Items)
	if f.afterRead != nil {
		f.afterRead()
	}
	return op, nil
}
func (f *approvalFixture) PlanDecision(context.Context, *auth.User, string, string, string, string) (contract.Decision, contract.WorkloadConstraints, error) {
	if f.revoked.Load() {
		return contract.Decision{}, contract.WorkloadConstraints{}, nil
	}
	return f.scope.Decision, f.scope.Constraints, nil
}
func (f *approvalFixture) Available() bool { return true }
func (f *approvalFixture) Get(_ context.Context, id uuid.UUID) (*store.ChangeReceipt, error) {
	return f.receipts[id], nil
}
func (f *approvalFixture) TrackedApply(_ context.Context, q changes.TrackedApplyRequest, apply changes.ApplyFunc) (*changes.TrackedApplyResult, error) {
	if prior, ok := f.receipts[q.OperationID]; ok {
		return &changes.TrackedApplyResult{Tracking: changes.ApplyTracking{OperationID: q.OperationID.String(), State: prior.State}}, nil
	}
	r := &store.ChangeReceipt{ID: q.OperationID, OwnerID: q.User.ID, ClusterID: q.ClusterID, ClusterGeneration: q.ClusterGen, ContentDigest: fmt.Sprintf("sha256:%x", sha256.Sum256(q.RawBody)), DocumentCount: 1, State: store.ReceiptApplying}
	f.receipts[q.OperationID] = r
	if f.beforeApply != nil {
		f.beforeApply()
	}
	outcome := apply(func(o changes.ApplyObservation) error {
		r.Objects = append(r.Objects, store.ReceiptObject{Group: o.Group, Version: o.Version, Resource: o.Resource, Kind: o.Kind, Namespace: o.Namespace, Name: o.Name, UID: o.UID, Action: o.Action, ErrorClass: o.ErrorClass})
		r.State = store.ReceiptApplied
		if o.Action == changes.ActionFailed {
			r.State = store.ReceiptFailed
		}
		return nil
	})
	return &changes.TrackedApplyResult{Results: outcome.Attempted, Tracking: changes.ApplyTracking{OperationID: r.ID.String(), State: r.State}}, nil
}

func TestAIApprovedOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		writes int
		status string
	}{
		{"race", 1, "succeeded"}, {"update", 1, "succeeded"}, {"pair", 2, "succeeded"},
		{"replacement", 0, "failed"}, {"changed version", 0, "failed"}, {"changed generation", 0, "failed"},
		{"divergence", 1, "diverged"}, {"dropped response", 1, "uncertain"}, {"revoked", 1, "succeeded"},
		{"audit unavailable", 0, "failed"}, {"wrong user", 0, ""}, {"stale digest", 0, ""}, {"expired", 0, ""}, {"no receipts", 0, ""},
		{"existing receipt", 0, "failed"}, {"modified payload", 0, "failed"}, {"advisory", 0, ""},
		{"receipt outage", 2, "succeeded"}, {"expiry race", 2, "succeeded"}, {"later edit", 1, "uncertain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, dep, svc := constraintExample(t)
			u := &auth.User{ID: "human", SessionID: "session", KubernetesUsername: "alice", KubernetesGroups: []string{"team"}}
			ctx := auth.ContextWithUser(t.Context(), u)
			mapper := meta.NewDefaultRESTMapper(nil)
			mapper.Add(dep.GroupVersionKind(), meta.RESTScopeNamespace)
			mapper.Add(svc.GroupVersionKind(), meta.RESTScopeNamespace)
			typed := fake.NewClientset()
			typed.PrependReactor("create", "selfsubjectaccessreviews", func(ktest.Action) (bool, runtime.Object, error) {
				return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: true}}, nil
			})
			var writes, stale atomic.Int32
			var mu sync.Mutex
			live := map[string]*unstructured.Unstructured{}
			pin := "absent"
			if tc.name == "update" || tc.name == "replacement" || tc.name == "changed version" {
				pin = "original"
				live["web"] = dep.DeepCopy()
				live["web"].SetUID("original")
				live["web"].SetResourceVersion("100")
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.Method == "GET" {
					parts := strings.Split(r.URL.Path, "/")
					o := live[parts[len(parts)-1]]
					if o == nil {
						w.WriteHeader(404)
						fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","reason":"NotFound","code":404}`)
						return
					}
					_ = json.NewEncoder(w).Encode(o)
					return
				}
				var o unstructured.Unstructured
				if json.NewDecoder(r.Body).Decode(&o) != nil || r.URL.Query().Get("fieldValidation") != "Strict" {
					w.WriteHeader(400)
					return
				}
				if r.URL.Query().Get("dryRun") != "All" {
					writes.Add(1)
					old := live[o.GetName()]
					if old == nil {
						if r.Method != "POST" || o.GetUID() != "" || o.GetResourceVersion() != "" {
							stale.Add(1)
						}
						o.SetUID("created")
					} else if r.Method != "PUT" || o.GetUID() != old.GetUID() || o.GetResourceVersion() != old.GetResourceVersion() {
						stale.Add(1)
					}
					if tc.name == "divergence" {
						_ = unstructured.SetNestedField(o.Object, int64(1), "spec", "replicas")
					}
					o.SetResourceVersion("101")
					live[o.GetName()] = &o
					if tc.name == "dropped response" {
						panic(http.ErrAbortHandler)
					}
				}
				_ = json.NewEncoder(w).Encode(&o)
			}))
			defer server.Close()
			dyn, err := dynamic.NewForConfig(&rest.Config{Host: server.URL, QPS: -1})
			if err != nil {
				t.Fatal(err)
			}
			target := &k8s.TargetSchema{ClusterID: "staging", Generation: "gen", Mapper: mapper}
			clients := previewClients{dyn, typed, target}
			q := contract.Scope{ActorID: u.ID, SessionID: u.SessionID, Groups: u.KubernetesGroups, ClusterID: "staging", Generation: "gen", BindingID: uuid.NewString(), PolicyRev: 3, AgentID: "deployment", AgentRev: 1, Namespaces: []string{"team"}, Targets: []string{"apps/v1/deployments/team/web/" + pin, "core/v1/services/team/entry/absent"}, ExpiresAt: time.Now().UTC().Add(time.Hour)}
			f := &approvalFixture{scope: Scope{Decision: contract.Decision{Allowed: true, Level: 3, Scope: q}, Constraints: c, GrantID: uuid.NewString(), OperationID: uuid.NewString()}, receipts: make(map[uuid.UUID]*store.ChangeReceipt)}
			raw, _ := json.Marshal(dep)
			if tc.name != "race" && tc.name != "update" {
				second, _ := json.Marshal(svc)
				raw = append(append(raw, []byte("\n---\n")...), second...)
			}
			if tc.name == "race" {
				f.scope.Decision.Scope.ExpiresAt = time.Now().In(time.FixedZone("test", -5*3600)).Add(time.Hour)
			}
			f.plan, err = (&Planner{Clients: clients}).Preview(ctx, f.scope, raw)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "race" {
				// Private Groups live outside wire JSON. Named timezone and
				// monotonic metadata are lost across the encrypted round trip.
				data, err := json.Marshal(f.plan)
				if err != nil {
					t.Fatal(err)
				}
				f.plan = Plan{}
				if err = json.Unmarshal(data, &f.plan); err != nil {
					t.Fatal(err)
				}
				f.plan.Scope.Groups = slices.Clone(u.KubernetesGroups)
			}
			f.beforeApply = func() {
				mu.Lock()
				defer mu.Unlock()
				switch tc.name {
				case "replacement":
					live["web"].SetUID("other")
				case "changed version":
					live["web"].SetResourceVersion("102")
				case "changed generation":
					target.Generation = "new"
				}
			}
			var e *Executor
			e = &Executor{Clients: clients, Policy: f, Store: f, Changes: f, OperationID: uuid.New(), ClusterID: "staging",
				Audit: func(_ context.Context, _ *auth.User, _ Plan, item *contract.OperationItem, run func() error) error {
					if tc.name == "audit unavailable" {
						return contract.ErrDispatchUnavailable
					}
					err := run()
					if err == nil && item.OperationID == f.plan.Items[0].OperationID {
						switch tc.name {
						case "receipt outage":
							// Read during finalization, then let the writer continue.
							id := uuid.MustParse(item.ReceiptID)
							receipt := f.receipts[id]
							delete(f.receipts, id)
							op, readErr := e.Operation(ctx, u, f.op.ID)
							f.receipts[id] = receipt
							if readErr != nil || op.Items[0].Status != "uncertain" || op.Items[1].Status != "pending" {
								t.Errorf("transient receipt outage: %+v %v", op, readErr)
							}
						case "later edit":
							return contract.ErrDispatchUnavailable // audit outcome failed
						}
					}
					return err
				}}
			digest := f.plan.Digest
			switch tc.name {
			case "wrong user":
				u.ID = "other"
			case "stale digest":
				digest = strings.Repeat("0", 64)
			case "expired":
				f.plan.ExpiresAt = time.Now().Add(-time.Second)
			case "no receipts":
				e.Changes = nil
			case "existing receipt":
				f.receipts[uuid.MustParse(f.plan.Items[0].OperationID)] = &store.ChangeReceipt{State: store.ReceiptApplied}
			case "modified payload":
				f.plan.Items[0].Request = []byte(strings.Replace(string(f.plan.Items[0].Request), `"replicas":2`, `"replicas":1`, 1))
			case "advisory":
				f.plan.Advisory = true
			case "revoked":
				f.beforeApply = func() {
					if writes.Load() > 0 {
						f.revoked.Store(true)
					}
				}
			}
			var successes atomic.Int32
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(func() {
					if _, err := e.Approve(ctx, u, f.plan.ID, digest); err == nil {
						successes.Add(1)
					}
				})
			}
			wg.Wait()
			if writes.Load() != int32(tc.writes) || stale.Load() != 0 {
				t.Fatalf("writes=%d want %d stale=%d", writes.Load(), tc.writes, stale.Load())
			}
			if tc.status == "" {
				if f.consumed.Load() || successes.Load() != 0 {
					t.Fatal("invalid approval consumed")
				}
				return
			}
			if len(f.op.Items) == 0 || f.op.Items[0].Status != tc.status {
				t.Fatalf("outcome=%+v", f.op.Items)
			}
			if tc.status == "succeeded" && tc.name != "revoked" {
				if successes.Load() != 1 || f.op.Items[len(f.op.Items)-1].Status != "succeeded" {
					t.Fatalf("successes=%d op=%+v", successes.Load(), f.op)
				}
			} else if successes.Load() != 0 || f.op.Items[1].Status == "pending" || f.op.Items[1].Status == "succeeded" {
				t.Fatalf("continued after failure: %+v", f.op)
			}
			if tc.name == "expiry race" {
				// The second item starts after the first read but before expiry.
				f.op.Items[1] = contract.OperationItem{OperationID: f.plan.Items[1].OperationID, Status: "pending"}
				f.afterRead = func() {
					f.op.Items[1].Status = "running"
					f.op.Items[1].ReceiptID = f.op.Items[1].OperationID
					f.expired = true
					f.afterRead = nil
				}
				op, err := e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[1].Status != "uncertain" {
					t.Fatalf("started item reported skipped: %+v %v", op, err)
				}
				f.afterRead = func() { f.op.PlanID = uuid.NewString(); f.afterRead = nil }
				if op, err = e.Operation(ctx, u, f.op.ID); err == nil || op.ID != "" {
					t.Fatalf("replaced plan accepted: %+v %v", op, err)
				}
			}
			if tc.name == "later edit" {
				mu.Lock()
				err := unstructured.SetNestedField(live["web"].Object, int64(1), "spec", "replicas")
				mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				op, err := e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[0].Status != "uncertain" || op.Items[1].Status != "skipped" {
					t.Fatalf("later edit attributed to admission: %+v %v", op, err)
				}
			}
			if tc.name == "dropped response" {
				f.op.Items[0].Status = "running" // process exited before recording the terminal state
				op, err := e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[0].Status != "uncertain" || op.Items[0].UID != "" || writes.Load() != 1 {
					t.Fatalf("attributed or replayed uncertain create: %+v %v", op, err)
				}
				f.expired = true
				f.op.Items[1].Status = "pending"
				op, err = e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[0].Status != "uncertain" || op.Items[1].Status != "skipped" {
					t.Fatalf("expired interruption: %+v %v", op, err)
				}
			}
			if tc.name == "replacement" {
				f.op.Items[0].Status = "running"
				f.op.Items[1].Status = "pending"
				op, err := e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[0].Status != "failed" || op.Items[1].Status != "skipped" {
					t.Fatalf("interrupted rejection: %+v %v", op, err)
				}
			}
			if tc.name == "divergence" {
				// The receipt records the API response UID, but the process
				// dies before recording the admission verdict. A later edit
				// restores the approved replica count on the same object.
				f.op.Items[0].Status, f.op.Items[0].UID = "running", ""
				f.op.Items[1].Status = "pending"
				mu.Lock()
				err := unstructured.SetNestedField(live["web"].Object, int64(2), "spec", "replicas")
				mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				op, err := e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[0].Status != "uncertain" || op.Items[0].UID != "" || op.Items[1].Status != "pending" || writes.Load() != 1 {
					t.Fatalf("later correction masked admission divergence: %+v %v", op, err)
				}
			}
			if tc.name == "race" {
				f.op.Items[0].Status = "uncertain"
				if f.op.Items[0].UID == "" {
					t.Fatal("missing admission UID")
				}
				op, err := e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[0].Status != "succeeded" {
					t.Fatalf("receipt recovery: %+v %v", op, err)
				}
				f.op.Items[0].ReceiptID = ""
				op, err = e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[0].Status == "succeeded" {
					t.Fatalf("attributed unrelated receipt: %+v %v", op, err)
				}
				f.op.Items[0].ReceiptID = f.op.Items[0].OperationID
				mu.Lock()
				live["web"].SetUID("replacement")
				mu.Unlock()
				op, err = e.Operation(ctx, u, f.op.ID)
				if err != nil || op.Items[0].Status == "succeeded" || writes.Load() != 1 {
					t.Fatalf("recovered by name: %+v %v", op, err)
				}
			}
		})
	}
}

func (f *approvalFixture) ScaleScope(context.Context, *auth.User, Plan) (Scope, error) {
	if f.revoked.Load() {
		return Scope{}, contract.ErrDispatchDenied
	}
	return f.scope, nil
}

func TestScaleApproval(t *testing.T) {
	for _, tc := range []string{"concurrent", "zero", "session", "expired", "edited", "policy", "admission", "revoked", "revoked after claim", "concurrent edit", "timeout", "diverged", "audit lost"} {
		t.Run(tc, func(t *testing.T) {
			u := &auth.User{ID: "human", SessionID: "session", KubernetesUsername: "alice", KubernetesGroups: []string{"team"}}
			ctx := auth.ContextWithUser(t.Context(), u)
			q, _ := contract.ReadSelectors("investigate", "apps/v1/deployments/team/web/uid1")
			q.ActorID, q.SessionID, q.Groups, q.ReadPrincipal = u.ID, u.SessionID, u.KubernetesGroups, u.KubernetesUsername
			q.ClusterID, q.Generation, q.BindingID, q.PolicyRev = "staging", "gen", uuid.NewString(), 3
			q.AccessID, q.AccessRev, q.InvestigationID, q.AgentPin = uuid.NewString(), 1, uuid.NewString(), uuid.NewString()
			q.RouteID, q.RouteRev, q.Model = uuid.NewString(), 1, "model"
			q.ExpiresAt = time.Now().UTC().Add(time.Hour)
			f := &approvalFixture{scope: Scope{OperationID: uuid.NewString(), ConversationJobID: uuid.NewString(), ConversationRevision: 1, Decision: contract.Decision{Allowed: true, Level: 3, Scope: q}}, receipts: map[uuid.UUID]*store.ChangeReceipt{}}
			meta := metav1.ObjectMeta{Name: "web", Namespace: "team", UID: "uid1", ResourceVersion: "7"}
			current, desired := int32(1), int32(2)
			if tc == "zero" {
				desired = 0
			}
			typed := fake.NewClientset(&apps.Deployment{ObjectMeta: meta, Spec: apps.DeploymentSpec{Replicas: &current}})
			var reviewing bool
			typed.PrependReactor("create", "selfsubjectaccessreviews", func(ktest.Action) (bool, runtime.Object, error) {
				return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: !reviewing || tc != "revoked"}}, nil
			})
			typed.PrependReactor("get", "deployments/scale", func(ktest.Action) (bool, runtime.Object, error) {
				return true, &autoscaling.Scale{ObjectMeta: meta, Spec: autoscaling.ScaleSpec{Replicas: current}}, nil
			})
			typed.PrependReactor("update", "deployments/scale", func(a ktest.Action) (bool, runtime.Object, error) {
				update := a.(ktest.UpdateActionImpl)
				if !slices.Equal(update.GetUpdateOptions().DryRun, []string{"All"}) {
					t.Error("unguarded typed write")
				}
				o := update.GetObject().(*autoscaling.Scale)
				if reviewing && tc == "admission" {
					o.Spec.Replicas++
				}
				return true, o, nil
			})
			dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
			var writes atomic.Int32
			dyn.PrependReactor("update", "*", func(a ktest.Action) (bool, runtime.Object, error) {
				writes.Add(1)
				obj := a.(ktest.UpdateAction).GetObject().(*unstructured.Unstructured)
				count, found, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
				if !f.consumed.Load() || f.op.Items[0].ReceiptID == "" || a.GetSubresource() != "scale" || obj.GetAPIVersion() != "autoscaling/v1" || obj.GetKind() != "Scale" || obj.GetName() != "web" || obj.GetNamespace() != "team" || obj.GetUID() != "uid1" || obj.GetResourceVersion() != "7" || !found || count != int64(desired) {
					t.Errorf("unsafe write %v", obj)
				}
				if tc == "zero" {
					unstructured.RemoveNestedField(obj.Object, "spec", "replicas")
				}
				if tc == "timeout" {
					return true, nil, context.DeadlineExceeded
				}
				if tc == "diverged" {
					_ = unstructured.SetNestedField(obj.Object, int64(4), "spec", "replicas")
				}
				return true, obj, nil
			})
			dyn.PrependReactor("get", "deployments", func(ktest.Action) (bool, runtime.Object, error) {
				return true, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"namespace": "team", "name": "web", "uid": "uid1", "generation": int64(3)}, "spec": map[string]any{"replicas": int64(2)}}}, nil
			})
			clients := previewClients{typed: typed, dyn: dyn, target: &k8s.TargetSchema{ClusterID: "staging", Generation: "gen"}}
			plan, err := (&Planner{Clients: clients}).PreviewScale(ctx, f.scope, ScaleDraft{Replicas: desired})
			if err != nil || !plan.ApprovalEligible {
				t.Fatalf("scale disabled %v", err)
			}
			f.plan = plan
			reviewing = true
			e := Executor{Store: f, Policy: f, Clients: clients, Changes: f, OperationID: uuid.New(), ClusterID: "staging", Audit: func(_ context.Context, _ *auth.User, _ Plan, _ *contract.OperationItem, apply func() error) error {
				err := apply()
				if tc == "audit lost" {
					return context.DeadlineExceeded
				}
				return err
			}}
			var want string
			var n int32
			switch tc {
			case "session":
				u.SessionID = "other"
			case "expired":
				f.plan.ExpiresAt = time.Now().Add(-time.Minute)
				f.plan.Digest, _ = contract.ScaleDigest(f.plan)
			case "edited":
				f.plan.Items[0].Scale.Desired++
			case "policy":
				f.scope.Decision.Scope.PolicyRev++
			case "revoked after claim":
				f.beforeApply = func() { f.revoked.Store(true) }
				want = "failed"
			case "concurrent edit":
				f.beforeApply = func() { meta.ResourceVersion = "8" }
				want = "failed"
			case "timeout":
				want, n = "uncertain", 1
			case "diverged":
				want, n = "diverged", 1
			case "concurrent", "audit lost", "zero":
				want, n = "succeeded", 1
			}
			approve := func() error { _, err := e.Approve(ctx, u, plan.ID, f.plan.Digest); return err }
			if tc == "concurrent" {
				ch := make(chan error, 2)
				for range 2 {
					go func() { ch <- approve() }()
				}
				if (<-ch == nil) == (<-ch == nil) {
					t.Fatal("expected one approval")
				}
			} else if err := approve(); (err == nil) != (tc == "zero") {
				t.Fatalf("unexpected approval result %v", err)
			}
			if approve() == nil || writes.Load() != n || f.consumed.Load() != (want != "") {
				t.Fatalf("writes %d consumed %t", writes.Load(), f.consumed.Load())
			}
			if want == "" {
				return
			}
			op, err := e.Operation(ctx, u, e.OperationID.String())
			if err != nil || len(op.Items) != 1 || op.Items[0].Status != want || writes.Load() != n {
				t.Fatalf("reload %+v %v", op, err)
			}
			if tc == "concurrent" {
				v, err := e.VerifyRollout(ctx, u, e.OperationID.String())
				if err != nil || len(v.Items) != 1 || v.Items[0].Status != "progressing" {
					t.Fatalf("verify %+v %v", v, err)
				}
			}
		})
	}
}
