package resources

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSortedPodPageMatchesBoxedPage(t *testing.T) {
	pods := []*corev1.Pod{testPod("a", "x", corev1.PodRunning), testPod("a-z", "z", corev1.PodPending), testPod("a", "y", corev1.PodFailed)}
	boxed := []any{pods[0], pods[1], pods[2]}
	for _, token := range []string{"", "1", "2", "3", "-1", "xyz"} {
		got, next := sortedPage(pods, 2, token)
		want, wantNext := paginateAny(boxed, 2, token)
		if !slices.Equal(got, want) || next != wantNext {
			t.Errorf("wrong page for %q", token)
		}
	}
	if got, next := sortedPage([]*corev1.Pod(nil), 1, ""); got == nil || len(got) != 0 || next != "" {
		t.Fatal("empty list contract changed")
	}
}

func TestFoldPodsPreservesHealthAndCapacity(t *testing.T) {
	pods := []*corev1.Pod{}
	for i, phase := range []corev1.PodPhase{corev1.PodRunning, corev1.PodPending, corev1.PodFailed, corev1.PodSucceeded, corev1.PodUnknown} {
		p := podWithResources(fmt.Sprint(i), phase, "10m", "20m", "64Mi", "128Mi")
		p.Spec.InitContainers = p.Spec.Containers
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}
		pods = append(pods, p)
	}
	now := metav1.Now()
	pods[0].DeletionTimestamp = &now
	var got podTotals
	foldPods(&got, pods[:1])
	foldPods(&got, pods[1:])
	if got.shape != (podShape{eligible: 1, crashloop: 1}) || got.summary != (PodSummary{Total: 5, Running: 1, Pending: 1, Failed: 1, Succeeded: 1}) {
		t.Fatal(got)
	}
	if got.capacity.CPURequests.MilliValue() != 20 || got.capacity.MemLimits.Value() != 256<<20 {
		t.Fatal(got.capacity)
	}
}

func TestCRDListWorkersIsolateFailures(t *testing.T) {
	var calls atomic.Int32
	h := GenericCRDHandler{Logger: slog.Default(), AccessChecker: NewPredicateAccessChecker(func(v, g, r, ns string) bool {
		calls.Add(1)
		if g == "panic" {
			panic("injected failure")
		}
		return g == "allowed" && r == "same"
	})}
	keys := []crdAccessKey{{"panic", "same"}, {"denied", "same"}, {"allowed", "same"}}
	result := h.batchCRDListAccess(t.Context(), &auth.User{}, keys)
	if len(result) != 1 || !result["allowed/same"] {
		t.Fatal(result)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := h.batchCRDListAccess(ctx, &auth.User{}, keys); len(got) != 0 || calls.Load() != 3 {
		t.Fatal("started work after cancellation")
	}
}
