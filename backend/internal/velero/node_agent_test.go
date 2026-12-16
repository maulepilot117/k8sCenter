package velero

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// nodeAgentPresent decides whether the wizards offer file-system backup as
// the working default, so a wrong answer sends volume data nowhere.
func TestNodeAgentPresent(t *testing.T) {
	ds := func(name string, ready int32) *appsv1.DaemonSet {
		return &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: veleroNamespace},
			Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: 2, NumberReady: ready},
		}
	}
	tests := []struct {
		name string
		objs []*appsv1.DaemonSet
		want bool
	}{
		{"absent", nil, false},
		{"present and ready", []*appsv1.DaemonSet{ds("node-agent", 2)}, true},
		{"legacy restic name", []*appsv1.DaemonSet{ds("restic", 1)}, true},
		{"present but no pod ready", []*appsv1.DaemonSet{ds("node-agent", 0)}, false},
		{"unrelated daemonset", []*appsv1.DaemonSet{ds("fluent-bit", 2)}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset()
			for _, d := range tt.objs {
				if _, err := cs.AppsV1().DaemonSets(veleroNamespace).Create(context.Background(), d, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if got := nodeAgentPresent(context.Background(), cs, veleroNamespace); got != tt.want {
				t.Errorf("nodeAgentPresent = %v, want %v", got, tt.want)
			}
		})
	}
}
