package resources

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/kubecenter/kubecenter/internal/k8s"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Bound remote list response bodies before decoding, then independently
// limit accepted objects by generated protobuf size. Each page is folded
// immediately. The object check also protects callers using injected clients.
const remoteDashboardBytes = 64 << 20
const remoteDashboardWorkers = 4

type dashboardBudget struct {
	remaining atomic.Int64
	wire      *k8s.ResponseBudget
}

func newDashboardBudget(bytes int64) *dashboardBudget {
	b := &dashboardBudget{wire: k8s.NewResponseBudget(bytes)}
	b.remaining.Store(bytes)
	return b
}

type sizedObject interface{ Size() int }

func foldPages[T sizedObject, R any](ctx context.Context, budget *dashboardBudget, list func(context.Context, metav1.ListOptions) ([]T, string, error), fold func(*R, []T)) (result R, count int, cause healthCause, err error) {
	opts := metav1.ListOptions{Limit: k8s.RemoteListPageSize}
	for range k8s.RemoteListMaxPages {
		if err := ctx.Err(); err != nil {
			return result, count, "", err
		}
		if budget.remaining.Load() <= 0 || budget.wire.Exceeded() {
			return result, count, healthCauseBudget, nil
		}
		batch, next, err := list(budget.wire.Context(ctx), opts)
		if err != nil {
			return result, count, "", err
		}
		if len(batch) > k8s.RemoteListPageSize {
			return result, count, "", fmt.Errorf("remote page exceeded limit")
		}
		var bytes int64
		for _, item := range batch {
			bytes += int64(item.Size())
		}
		if budget.remaining.Add(-bytes) < 0 {
			return result, count, healthCauseBudget, nil
		}
		fold(&result, batch)
		count += len(batch)
		if next == "" {
			return result, count, "", nil
		}
		opts.Continue = next
	}
	return result, count, healthCauseTruncated, nil
}

type nodeTotals struct {
	shape    nodeShape
	capacity capacityTotals
}

func foldNodes(t *nodeTotals, page []*corev1.Node) {
	s := shapeNodes(page)
	t.shape.total += s.total
	t.shape.ready += s.ready
	t.shape.pressure += s.pressure
	c := aggregateCapacity(page, nil)
	t.capacity.CPUAllocatable.Add(c.CPUAllocatable)
	t.capacity.MemAllocatable.Add(c.MemAllocatable)
}

type podTotals struct {
	summary  PodSummary
	shape    podShape
	capacity capacityTotals
}

func foldPods(t *podTotals, page []*corev1.Pod) {
	s := shapePods(page)
	t.shape.eligible += s.eligible
	t.shape.crashloop += s.crashloop
	_, summary, _ := aggregateCounts(nil, page, 0)
	t.summary.Total += summary.Total
	t.summary.Running += summary.Running
	t.summary.Pending += summary.Pending
	t.summary.Failed += summary.Failed
	t.summary.Succeeded += summary.Succeeded
	c := aggregateCapacity(nil, page)
	t.capacity.CPURequests.Add(c.CPURequests)
	t.capacity.MemRequests.Add(c.MemRequests)
	t.capacity.CPULimits.Add(c.CPULimits)
	t.capacity.MemLimits.Add(c.MemLimits)
}

func foldWorkloads[T any](shape func([]T) workloadShape) func(*workloadShape, []T) {
	return func(t *workloadShape, page []T) { *t = t.plus(shape(page)) }
}

// Storage is the only cross-section join. Keep a histogram of unbound
// claims rather than all PVCs. An unset class resolves to the default,
// whereas an explicit empty class means static binding.
type pendingClaims struct {
	selected, implicit int
	explicit           map[string]int
}

func foldClaims(t *pendingClaims, page []*corev1.PersistentVolumeClaim) {
	if t.explicit == nil {
		t.explicit = make(map[string]int)
	}
	for _, claim := range page {
		if claim.Status.Phase == corev1.ClaimBound {
			continue
		}
		if _, ok := claim.Annotations["volume.kubernetes.io/selected-node"]; ok {
			t.selected++
			continue
		}
		if claim.Spec.StorageClassName == nil {
			t.implicit++
			continue
		}
		t.explicit[*claim.Spec.StorageClassName]++
	}
}

type bindingClasses struct {
	defaultClass string
	wait         map[string]bool
}

func foldClasses(t *bindingClasses, page []*storagev1.StorageClass) {
	if t.wait == nil {
		t.wait = make(map[string]bool)
	}
	if t.defaultClass == "" {
		t.defaultClass = defaultStorageClassName(page)
	}
	for _, sc := range page {
		t.wait[sc.Name] = sc.VolumeBindingMode != nil && *sc.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer
	}
}
func (t pendingClaims) pending(classes bindingClasses) int {
	n := t.selected
	if !classes.wait[classes.defaultClass] {
		n += t.implicit
	}
	for class, count := range t.explicit {
		if !classes.wait[class] {
			n += count
		}
	}
	return n
}
