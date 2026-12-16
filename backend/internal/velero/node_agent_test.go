package velero

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// nodeAgentPresent decides whether the wizards offer file-system backup as
// the working default and whether they warn that it cannot work, so a wrong
// answer either hides a backup that saves nothing or raises a false alarm.
// Only a definite answer may be true or false: a lookup that failed for any
// other reason than "not found" is unknown (nil).
func TestNodeAgentPresent(t *testing.T) {
	ds := func(name string, ready int32) *appsv1.DaemonSet {
		return &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: veleroNamespace},
			Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: 2, NumberReady: ready},
		}
	}
	yes, no := true, false
	forbidden := apierrors.NewForbidden(appsv1.Resource("daemonsets"), "node-agent", errors.New("denied"))
	tests := []struct {
		name   string
		objs   []*appsv1.DaemonSet
		getErr error // returned for every Get when set
		want   *bool
	}{
		{"absent", nil, nil, &no},
		{"present and ready", []*appsv1.DaemonSet{ds("node-agent", 2)}, nil, &yes},
		{"legacy restic name", []*appsv1.DaemonSet{ds("restic", 1)}, nil, &yes},
		{"present but no pod ready", []*appsv1.DaemonSet{ds("node-agent", 0)}, nil, &no},
		{"unrelated daemonset", []*appsv1.DaemonSet{ds("fluent-bit", 2)}, nil, &no},
		{"lookup forbidden is unknown", nil, forbidden, nil},
		{"lookup timeout is unknown", nil, apierrors.NewTimeoutError("slow", 1), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset()
			for _, d := range tt.objs {
				if _, err := cs.AppsV1().DaemonSets(veleroNamespace).Create(context.Background(), d, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if tt.getErr != nil {
				cs.PrependReactor("get", "daemonsets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.getErr
				})
			}
			got := nodeAgentPresent(context.Background(), cs, veleroNamespace)
			switch {
			case tt.want == nil && got != nil:
				t.Errorf("nodeAgentPresent = %v, want nil (unknown)", *got)
			case tt.want != nil && (got == nil || *got != *tt.want):
				t.Errorf("nodeAgentPresent = %v, want %v", fmtBoolPtr(got), *tt.want)
			}
		})
	}
}

// One candidate name failing must not hide a ready agent under the other.
func TestNodeAgentPresentReadyWinsOverAFailedLookup(t *testing.T) {
	cs := fake.NewSimpleClientset(&appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "restic", Namespace: veleroNamespace},
		Status:     appsv1.DaemonSetStatus{NumberReady: 1},
	})
	cs.PrependReactor("get", "daemonsets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.GetAction).GetName() == "node-agent" {
			return true, nil, apierrors.NewTimeoutError("slow", 1)
		}
		return false, nil, nil
	})
	if got := nodeAgentPresent(context.Background(), cs, veleroNamespace); got == nil || !*got {
		t.Errorf("nodeAgentPresent = %v, want true", fmtBoolPtr(got))
	}
}

func fmtBoolPtr(b *bool) any {
	if b == nil {
		return "nil"
	}
	return *b
}
