package limits

import (
	"log/slog"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCheckerReconcilesQuotaRevisions(t *testing.T) {
	q := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "ns", UID: "a", ResourceVersion: "1"}, Status: corev1.ResourceQuotaStatus{
		Hard: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100")},
		Used: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50")},
	}}
	inf := newTestInformerSource([]*corev1.ResourceQuota{q}, nil)
	notifier := &mockNotifier{}
	checker := NewChecker(NewHandler(inf, nil, slog.Default()), notifier, 0, slog.Default())
	check := func(count int) {
		t.Helper()
		checker.check(t.Context())
		if notifier.count() != count {
			t.Fatalf("notifications %d, want %d", notifier.count(), count)
		}
	}
	check(0)
	q.Annotations = map[string]string{AnnotationWarnThreshold: "40", AnnotationCriticalThreshold: "70"}
	check(1)
	check(1)
	q.ResourceVersion = "2"
	q.Status.Used[corev1.ResourceCPU] = resource.MustParse("80")
	check(2)
	q.UID = "b"
	check(3)
	inf.quotaLister.quotas = nil
	check(3)
	if len(checker.utilization) != 0 || len(checker.lastState) != 0 {
		t.Fatal("deleted quota retained")
	}
}
