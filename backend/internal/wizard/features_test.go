package wizard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// gatedCluster fakes an API server whose feature gates are all on or all
// off: off rejects minReplicas 0 and drops tolerance and maxUnavailable, the
// way the real registry strategies do. It also records whether every create
// was a dry run.
func gatedCluster(t *testing.T, on bool) (*fake.Clientset, *bool) {
	t.Helper()
	cs := fake.NewClientset()
	allDryRun := true
	cs.PrependReactor("create", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		ca := a.(k8stesting.CreateActionImpl)
		if len(ca.CreateOptions.DryRun) != 1 || ca.CreateOptions.DryRun[0] != "All" {
			allDryRun = false
		}
		switch obj := ca.GetObject().(type) {
		case *autoscalingv2.HorizontalPodAutoscaler:
			if !on && *obj.Spec.MinReplicas == 0 {
				return true, nil, apierrors.NewInvalid(schema.GroupKind{Group: "autoscaling", Kind: "HorizontalPodAutoscaler"}, "x",
					field.ErrorList{field.Invalid(field.NewPath("spec", "minReplicas"), 0, "must be greater than or equal to 1")})
			}
			if !on && obj.Spec.Behavior != nil {
				obj.Spec.Behavior.ScaleUp.Tolerance = nil
			}
			return true, obj, nil
		case *appsv1.StatefulSet:
			if !on {
				obj.Spec.UpdateStrategy.RollingUpdate.MaxUnavailable = nil
			}
			return true, obj, nil
		}
		return false, nil, nil
	})
	return cs, &allDryRun
}

func TestProbeWizardFeatures(t *testing.T) {
	for _, on := range []bool{true, false} {
		cs, allDryRun := gatedCluster(t, on)
		f := ProbeWizardFeatures(context.Background(), cs, "default")
		if !f.complete() {
			t.Fatalf("on=%v: incomplete answer %+v", on, f)
		}
		if *f.HPAScaleToZero != on || *f.HPATolerance != on || *f.StatefulSetMaxUnavailable != on {
			t.Errorf("on=%v: got scaleToZero=%v tolerance=%v maxUnavailable=%v", on, *f.HPAScaleToZero, *f.HPATolerance, *f.StatefulSetMaxUnavailable)
		}
		if !*allDryRun {
			t.Errorf("on=%v: a probe was not a dry run", on)
		}
	}
}

func TestProbeWizardFeatures_ForbiddenIsUnknown(t *testing.T) {
	cs := fake.NewClientset()
	cs.PrependReactor("create", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", errors.New("no"))
	})
	f := ProbeWizardFeatures(context.Background(), cs, "default")
	if f.HPAScaleToZero != nil || f.HPATolerance != nil || f.StatefulSetMaxUnavailable != nil {
		t.Errorf("forbidden must answer unknown, got %+v", f)
	}
}

type countingClients struct {
	cs    kubernetes.Interface
	calls int
}

func (c *countingClients) ClientForCluster(context.Context, string, string, []string) (kubernetes.Interface, error) {
	c.calls++
	return c.cs, nil
}

func TestHandleFeatures_CachesCompleteAnswers(t *testing.T) {
	cs, _ := gatedCluster(t, true)
	clients := &countingClients{cs: cs}
	now := time.Unix(0, 0)
	h := &FeatureHandler{Clients: clients, now: func() time.Time { return now }}

	get := func(ns string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/wizards/features?namespace="+ns, nil)
		r = r.WithContext(auth.ContextWithUser(r.Context(), &auth.User{Username: "u", KubernetesUsername: "u"}))
		w := httptest.NewRecorder()
		h.HandleFeatures(w, r)
		return w
	}

	if w := get("Bad_NS"); w.Code != http.StatusBadRequest {
		t.Fatalf("bad namespace: status %d", w.Code)
	}
	w := get("default")
	var body struct{ Data WizardFeatures }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Data.HPATolerance == nil || !*body.Data.HPATolerance {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	get("default")
	if clients.calls != 1 {
		t.Errorf("second request should be cached, client resolved %d times", clients.calls)
	}
	now = now.Add(featureCacheTTL + time.Second)
	get("default")
	if clients.calls != 2 {
		t.Errorf("expired entry should re-probe, client resolved %d times", clients.calls)
	}
	h.Evict(middleware.ClusterIDFromContext(context.Background()))
	get("default")
	if clients.calls != 3 {
		t.Errorf("evicted entry should re-probe, client resolved %d times", clients.calls)
	}
}

func TestHandleFeatures_IncompleteAnswersAreNotCached(t *testing.T) {
	forbidden := fake.NewClientset()
	forbidden.PrependReactor("create", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", errors.New("no"))
	})
	clients := &countingClients{cs: forbidden}
	h := &FeatureHandler{Clients: clients}
	get := func() WizardFeatures {
		r := httptest.NewRequest(http.MethodGet, "/wizards/features?namespace=default", nil)
		r = r.WithContext(auth.ContextWithUser(r.Context(), &auth.User{Username: "u", KubernetesUsername: "u"}))
		w := httptest.NewRecorder()
		h.HandleFeatures(w, r)
		var body struct{ Data WizardFeatures }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		return body.Data
	}

	get()
	get()
	if clients.calls != 2 {
		t.Fatalf("an incomplete answer must not be cached, client resolved %d times", clients.calls)
	}
	clients.cs, _ = gatedCluster(t, true)
	if f := get(); !f.complete() {
		t.Fatalf("permissive cluster should answer completely, got %+v", f)
	}
	get()
	if clients.calls != 3 {
		t.Errorf("a complete answer should be cached, client resolved %d times", clients.calls)
	}
}

func TestInvalidField(t *testing.T) {
	gk := schema.GroupKind{Group: "autoscaling", Kind: "HorizontalPodAutoscaler"}
	invalid := func(path *field.Path) error {
		return apierrors.NewInvalid(gk, "x", field.ErrorList{field.Invalid(path, 0, "bad")})
	}
	noDetails := &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonInvalid, Code: http.StatusUnprocessableEntity}}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"named field", invalid(field.NewPath("spec", "minReplicas")), true},
		{"other field", invalid(field.NewPath("spec", "maxReplicas")), false},
		{"no details", noDetails, false},
		{"not invalid", apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", errors.New("no")), false},
		{"plain error", errors.New("boom"), false},
	}
	for _, c := range cases {
		if got := invalidField(c.err, "spec.minReplicas"); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}

	// An unrelated 422 must leave scale to zero unknown, not "off".
	cs := fake.NewClientset()
	cs.PrependReactor("create", "horizontalpodautoscalers", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, invalid(field.NewPath("spec", "metrics"))
	})
	if got := probeScaleToZero(context.Background(), cs, "default"); got != nil {
		t.Errorf("unrelated 422: got %v, want unknown", *got)
	}
}
