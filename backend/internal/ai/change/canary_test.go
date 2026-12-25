package change

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktest "k8s.io/client-go/testing"
)

// Both the HTTP fixture and the guarded kind fixture reject any other identity.
type canaryRouter struct {
	k8s.ClusterClients
	typed      kubernetes.Interface
	config     *rest.Config
	generation string
}

func (r *canaryRouter) TargetSchemaFor(_ context.Context, id, user string, groups []string) (*k8s.TargetSchema, error) {
	if id != "staging" || user != "kubecenter-monitor:pilot" || len(groups) != 0 {
		return nil, contract.ErrDispatchDenied
	}
	return &k8s.TargetSchema{ClusterID: id, Generation: r.generation}, nil
}
func (r *canaryRouter) ClientForCluster(ctx context.Context, id, user string, groups []string) (kubernetes.Interface, error) {
	if _, err := r.TargetSchemaFor(ctx, id, user, groups); err != nil {
		return nil, err
	}
	return r.typed, nil
}
func (r *canaryRouter) RESTConfigForCluster(ctx context.Context, id, user string, groups []string) (*rest.Config, error) {
	if _, err := r.TargetSchemaFor(ctx, id, user, groups); err != nil {
		return nil, err
	}
	return rest.CopyConfig(r.config), nil
}

type canaryReceipts struct {
	request     changes.TrackedApplyRequest
	scenario    string
	observation changes.ApplyObservation
}

func (*canaryReceipts) Available() bool { return true }
func (c *canaryReceipts) TrackedApply(_ context.Context, req changes.TrackedApplyRequest, apply changes.ApplyFunc) (*changes.TrackedApplyResult, error) {
	prior := c.request.OperationID
	c.request = req
	tr := changes.ApplyTracking{OperationID: req.OperationID.String(), State: store.ReceiptApplied, ClusterID: req.ClusterID, ClusterGeneration: req.ClusterGen, RecordedThrough: 1}
	if prior == req.OperationID || c.scenario == "duplicate" {
		return &changes.TrackedApplyResult{Tracking: tr}, nil
	}
	if c.scenario == "insert failure" {
		return nil, errors.New("insert")
	}
	outcome := apply(func(obs changes.ApplyObservation) error {
		c.observation = obs
		if obs.Action == changes.ActionFailed {
			tr.State = store.ReceiptFailed
		}
		if c.scenario == "append failure" {
			return errors.New("append")
		}
		return nil
	})
	if c.scenario == "lost finalize" {
		tr.State = store.ReceiptUnknown
	}
	if c.scenario == "wrong receipt" {
		tr.OperationID = uuid.NewString()
	}
	return &changes.TrackedApplyResult{Tracking: tr, Results: outcome.Attempted}, nil
}

func canaryFixture(t *testing.T, scenario string) (canaryTarget, remediation.Permit, *appsv1.Deployment, *atomic.Int32) {
	t.Helper()
	now := time.Now().UTC()
	p := remediation.Permit{
		Rule: remediation.Rule{
			Namespace: "team", Name: "web", UID: "pin", IdentityID: "pilot",
			Limits: remediation.Limits{
				Effect: "scale-up", MinReplicas: 1, MaxReplicas: 3, Delta: 1, CPUThreshold: 80,
				CooldownSeconds: 60, MaxAttempts: 1, HealthDeadlineSeconds: 10,
				WindowStart: now.Add(-time.Minute), WindowEnd: now.Add(time.Hour), ExpiresAt: now.Add(time.Hour),
			},
		},
		OperationID: uuid.NewString(), ClusterID: "staging", Generation: "gen",
		BindingID: uuid.NewString(), MonitorID: uuid.NewString(), MonitorRevision: 1,
		OwnerID: "owner", ReviewerID: "reviewer", ReviewID: "record", Level: 4, Approved: true, Disposable: true,
	}
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "web", UID: "pin", ResourceVersion: "42", Generation: 7},
		Spec:       appsv1.DeploymentSpec{Replicas: new(int32(1))},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 7, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue}},
		},
	}
	typed := fake.NewClientset()
	typed.PrependReactor("get", "deployments", func(a ktest.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != "team" || a.(ktest.GetAction).GetName() != "web" {
			t.Fatal("unexpected read")
		}
		return true, d.DeepCopy(), nil
	})
	writes := new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
		if r.Method != "PATCH" || r.URL.Path != "/apis/apps/v1/namespaces/team/deployments/web/scale" ||
			r.Header.Get("Content-Type") != "application/json-patch+json" || r.Header.Get("Impersonate-User") != "kubecenter-monitor:pilot" ||
			r.Header.Get("Impersonate-Group") != "" || r.URL.Query().Has("dryRun") {
			t.Errorf("unexpected write %s %s", r.Method, r.URL)
		}
		var got []map[string]any
		want := []map[string]any{
			{"op": "test", "path": "/metadata/uid", "value": "pin"},
			{"op": "test", "path": "/metadata/resourceVersion", "value": "42"},
			{"op": "test", "path": "/spec/replicas", "value": float64(1)},
			{"op": "replace", "path": "/spec/replicas", "value": float64(2)},
		}
		if json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("patch %v", got)
		}
		w.Header().Set("Content-Type", "application/json")
		if scenario == "retry after" {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if scenario == "lost response" {
			return
		}
		uid := "pin"
		if scenario == "replaced response" {
			uid = "changed"
		}
		count := 2
		if scenario == "mutated scale" {
			count = 3
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"kind": "Scale", "apiVersion": "autoscaling/v1",
			"metadata": map[string]any{"namespace": "team", "name": "web", "uid": uid, "resourceVersion": "43"},
			"spec":     map[string]int{"replicas": count},
		})
	}))
	t.Cleanup(server.Close)
	router := &canaryRouter{typed: typed, generation: "gen", config: &rest.Config{Host: server.URL, Impersonate: rest.ImpersonationConfig{UserName: "kubecenter-monitor:pilot"}}}
	metrics := func(_ context.Context, _ remediation.Permit, dep *appsv1.Deployment, event string) (remediation.Observation, error) {
		if event != "trigger" || dep.Name != "web" {
			t.Fatal("wrong event")
		}
		return remediation.Observation{UID: "pin", ResourceVersion: "42", Health: "degraded", CPUPercent: new(91), Attempts: new(0), ActiveOperations: new(0), ObservedAt: now}, nil
	}
	return canaryTarget{Clients: router, Changes: &canaryReceipts{scenario: scenario}, Metrics: metrics}, p, d, writes
}

func TestCanaryTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		writes int32
	}{
		{"ok", 1}, {"duplicate", 0}, {"insert failure", 0}, {"append failure", 1}, {"lost finalize", 1}, {"wrong receipt", 1},
		{"retry after", 1}, {"lost response", 1}, {"replaced response", 1}, {"mutated scale", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, p, _, writes := canaryFixture(t, tc.name)
			s, err := c.Observe(t.Context(), p, "trigger")
			if err != nil {
				t.Fatal(err)
			}
			fence := func(context.Context) error {
				req := c.Changes.(*canaryReceipts).request
				if req.OperationID.String() != p.OperationID || req.User.ID != p.OwnerID || req.User.KubernetesUsername != "kubecenter-monitor:pilot" ||
					len(req.Docs) != 1 || req.Docs[0].GetKind() != "Deployment" || req.Docs[0].GetName() != "web" || len(req.RawBody) == 0 || writes.Load() != 0 {
					t.Fatal("missing or incorrect prior intent")
				}
				return nil
			}
			err = c.Scale(t.Context(), p, s, 2, fence, fence)
			if (err == nil) != (tc.name == "ok") || writes.Load() != tc.writes {
				t.Fatalf("err=%v writes=%d", err, writes.Load())
			}
			if tc.name == "lost response" && c.Changes.(*canaryReceipts).observation.ErrorClass != changes.ErrorClassIndeterminate {
				t.Fatal("receipt must record uncertainty for an unconfirmed write")
			}
			if tc.name == "ok" && (c.Scale(t.Context(), p, s, 2, fence, fence) == nil || writes.Load() != 1) {
				t.Fatal("replayed")
			}
		})
	}
}

func TestCanaryFence(t *testing.T) {
	for _, name := range []string{"owner", "HPA", "HPA denied", "UID", "version", "generation", "replicas", "terminating", "paused",
		"metric", "misbound", "registration", "fence", "replaced during fence", "HPA during fence", "bad route", "wrong delta"} {
		t.Run(name, func(t *testing.T) {
			c, p, d, writes := canaryFixture(t, name)
			s, err := c.Observe(t.Context(), p, "trigger")
			if err != nil {
				t.Fatal(err)
			}
			router := c.Clients.(*canaryRouter)
			dest := 2
			switch name {
			case "owner":
				d.OwnerReferences = []metav1.OwnerReference{{Kind: "Operator"}}
			case "HPA", "HPA denied":
				router.typed.(*fake.Clientset).PrependReactor("list", "horizontalpodautoscalers", func(a ktest.Action) (bool, runtime.Object, error) {
					if name == "HPA denied" {
						return true, nil, contract.ErrDispatchDenied
					}
					target := autoscalingv2.CrossVersionObjectReference{APIVersion: "extensions/v1beta1", Kind: "Deployment", Name: "web"}
					return true, &autoscalingv2.HorizontalPodAutoscalerList{Items: []autoscalingv2.HorizontalPodAutoscaler{
						{}, {Spec: autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: target}},
					}}, nil
				})
			case "UID":
				d.UID = "new"
			case "version":
				d.ResourceVersion = "43"
			case "generation":
				d.Generation++
				d.Status.ObservedGeneration++
			case "replicas":
				*d.Spec.Replicas = 2
			case "terminating":
				d.DeletionTimestamp = new(metav1.Now())
			case "paused":
				d.Spec.Paused = true
			case "metric", "misbound", "registration":
				orig := c.Metrics
				c.Metrics = func(ctx context.Context, p remediation.Permit, d *appsv1.Deployment, id string) (remediation.Observation, error) {
					o, err := orig(ctx, p, d, id)
					switch name {
					case "registration":
						router.generation = "changed"
					case "misbound":
						o.UID = "other"
					case "metric":
						*o.CPUPercent = 92
					}
					return o, err
				}
			case "bad route":
				router.config.Impersonate.UserName = "admin"
			case "wrong delta":
				dest = 3
			}
			check := func(context.Context) error {
				if name == "replaced during fence" {
					router.generation = "changed"
				}
				if name == "HPA during fence" {
					hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "new", Namespace: "team"}}
					hpa.Spec.ScaleTargetRef = autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"}
					if _, err := router.typed.AutoscalingV2().HorizontalPodAutoscalers("team").Create(t.Context(), hpa, metav1.CreateOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			err = c.Scale(t.Context(), p, s, dest, check, func(context.Context) error {
				if name == "fence" {
					return contract.ErrDispatchDenied
				}
				return nil
			})
			if err == nil || writes.Load() != 0 {
				t.Fatalf("err=%v writes=%d", err, writes.Load())
			}
			if c.Changes.(*canaryReceipts).observation.ErrorClass == changes.ErrorClassIndeterminate {
				t.Fatal("failed preflight misclassified as possible write")
			}
		})
	}
}

func TestCanaryHealth(t *testing.T) {
	c, p, d, _ := canaryFixture(t, "ok")
	s, err := c.Observe(t.Context(), p, "trigger")
	if err != nil {
		t.Fatal(err)
	}
	*d.Spec.Replicas = 2
	d.Generation++
	d.ResourceVersion = "43"
	if ok, err := c.Healthy(t.Context(), p, s, 2); err != nil || ok {
		t.Fatalf("in flight: %v %v", ok, err)
	}
	d.Status.ObservedGeneration = d.Generation
	d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas = 2, 2, 2, 2
	if ok, err := c.Healthy(t.Context(), p, s, 2); err != nil || !ok {
		t.Fatalf("healthy: %v %v", ok, err)
	}
	for _, alter := range []func(*appsv1.Deployment){
		func(d *appsv1.Deployment) { d.Generation++ },
		func(d *appsv1.Deployment) { d.Status.Replicas++ },
		func(d *appsv1.Deployment) { d.UID = "replacement" },
		func(d *appsv1.Deployment) { d.Status.Conditions[0].Status = corev1.ConditionUnknown },
		func(d *appsv1.Deployment) { d.Status.Conditions = nil },
		func(d *appsv1.Deployment) { d.Status.UnavailableReplicas = 5 },
		func(d *appsv1.Deployment) {
			d.Status.Conditions = append(d.Status.Conditions, appsv1.DeploymentCondition{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue})
		},
	} {
		original := d.DeepCopy()
		alter(d)
		if ok, err := c.Healthy(t.Context(), p, s, 2); ok || err == nil {
			t.Errorf("accepted unexpected impact %v", d)
		}
		*d = *original
	}
	typed := c.Clients.(*canaryRouter).typed
	_, err = typed.AutoscalingV2().HorizontalPodAutoscalers("team").Create(t.Context(), &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "new-autoscaler"},
		Spec:       autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := c.Healthy(t.Context(), p, s, 2); ok || err == nil {
		t.Fatal("accepted new HPA after scale")
	}
}

func TestCanaryObservation(t *testing.T) {
	c, p, _, _ := canaryFixture(t, "ok")
	orig := c.Metrics
	evidence := remediation.Observation{UID: "pin", ResourceVersion: "42", Health: "degraded", CPUPercent: new(90), ObservedAt: time.Now(), Attempts: new(0), ActiveOperations: new(0)}
	c.Metrics = func(context.Context, remediation.Permit, *appsv1.Deployment, string) (remediation.Observation, error) {
		return evidence, nil
	}
	s, err := c.Observe(t.Context(), p, "trigger")
	if err != nil {
		t.Fatal(err)
	}
	*evidence.CPUPercent = 100
	if *s.Observation.CPUPercent != 90 {
		t.Fatal("metrics changed after observation")
	}
	for _, controller := range []string{"hpa", "unknown"} {
		evidence.Controller = controller
		if _, err := c.Observe(t.Context(), p, "trigger"); err == nil {
			t.Errorf("accepted controller evidence %q", controller)
		}
	}
	evidence.Controller, evidence.Replicas = "none", new(3)
	if _, err := c.Observe(t.Context(), p, "trigger"); err == nil {
		t.Error("accepted conflicting replica count")
	}
	c.Metrics = func(ctx context.Context, p remediation.Permit, d *appsv1.Deployment, id string) (remediation.Observation, error) {
		o, err := orig(ctx, p, d, id)
		o.ResourceVersion = "previous"
		return o, err
	}
	if _, err := c.Observe(t.Context(), p, "trigger"); err == nil {
		t.Fatal("accepted stale event")
	}
}
