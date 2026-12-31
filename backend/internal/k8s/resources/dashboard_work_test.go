package resources

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/kubecenter/kubecenter/internal/alerting"
	"github.com/kubecenter/kubecenter/internal/auth"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type dashboardStore struct {
	alerting.Store
	reads  int
	alerts []alerting.AlertEvent
}

func (s *dashboardStore) ActiveAlerts(context.Context) ([]alerting.AlertEvent, error) {
	s.reads++
	return s.alerts, nil
}

func TestDashboardAuthorizedSnapshot(t *testing.T) {
	h, _ := testHandler(t)
	var mu sync.Mutex
	calls := map[string]int{}
	h.AccessChecker = NewRecordingAccessChecker(func(cluster, user string, groups []string, verb, kind, ns string) {
		mu.Lock()
		defer mu.Unlock()
		if cluster != "local" || user != "admin" || !slices.Equal(groups, []string{"system:masters"}) || verb != "list" || ns != "" {
			t.Errorf("wrong identity or scope: %s %s %v %s %s", cluster, user, groups, verb, ns)
		}
		calls[kind]++
	})
	store := &dashboardStore{alerts: []alerting.AlertEvent{
		{AlertName: "Watchdog", Namespace: "ns", Severity: "critical"},
		{AlertName: "DeadMansSwitch", Namespace: "ns", Severity: "warning"},
		{AlertName: "Fire", Namespace: "ns", Severity: "critical"},
		{AlertName: "Hidden", Namespace: "other", Severity: "critical"},
	}}
	visibility := 0
	h.Alerts = &alerting.AlertCountAdapter{Store: store, ReadableNamespaces: func(ctx context.Context, user *auth.User) ([]string, bool, error) {
		visibility++
		return []string{"ns"}, false, nil
	}}
	_, summary := callDashboard(t, h)
	if summary.Alerts.Active != 4 || summary.Alerts.Critical != 3 || store.reads != 1 {
		t.Fatalf("admin totals %+v, reads %d", summary.Alerts, store.reads)
	}
	if len(calls) != 9 {
		t.Fatalf("checks: %v", calls)
	}
	for k, n := range calls {
		if n != 1 {
			t.Errorf("%s checked %d times", k, n)
		}
	}
	ctx := auth.ContextWithUser(t.Context(), &auth.User{Username: "viewer"})
	tile, health := h.dashboardAlerts(ctx, true)
	if tile.Active != 3 || tile.Critical != 2 || health.value.active != 1 || health.value.critical != 1 || visibility != 1 || store.reads != 2 {
		t.Fatalf("viewer tile=%+v health=%+v visibility=%d reads=%d", tile, health, visibility, store.reads)
	}
	store.alerts = store.alerts[:2]
	tile, health = h.dashboardAlerts(ctx, true)
	if tile.Active != 2 || health.value.active != 0 || health.value.critical != 0 || store.reads != 3 {
		t.Fatalf("heartbeat-only tile=%+v health=%+v", tile, health)
	}
	_, health = h.dashboardAlerts(ctx, false)
	if health.state != healthReadDenied || store.reads != 3 {
		t.Error("read despite denial")
	}
	h.Alerts = &alerting.AlertCountAdapter{Store: store, ReadableNamespaces: func(context.Context, *auth.User) ([]string, bool, error) {
		return nil, false, errors.New("unavailable")
	}}
	_, health = h.dashboardAlerts(ctx, true)
	if health.state != healthReadUnavailable || store.reads != 3 {
		t.Error("failed visibility exposed totals")
	}
}

func TestIndexedCountsFollowReplaceAndDelete(t *testing.T) {
	h, _ := testHandler(t)
	idx := h.Informers.Factory().Core().V1().Pods().Informer().GetIndexer()
	pod := runningPod("ns", "p")
	if err := idx.Replace([]any{pod, runningPod("other", "q")}, "1"); err != nil {
		t.Fatal(err)
	}
	check := func(ns string, want int) {
		t.Helper()
		got := h.countResources(t.Context(), &auth.User{}, ns)
		if len(got) != len(countedKinds(ns)) || got["pods"] != want {
			t.Fatalf("%q: %v", ns, got)
		}
	}
	check("", 2)
	check("ns", 1)
	if err := idx.Delete(pod); err != nil {
		t.Fatal(err)
	}
	check("ns", 0)
	if err := idx.Replace([]any{runningPod("ns", "new")}, "2"); err != nil {
		t.Fatal(err)
	}
	check("other", 0)
	check("", 1)
	h.AccessChecker = NewDenyResourcesAccessChecker("pods")
	if _, ok := h.countResources(t.Context(), &auth.User{}, "ns")["pods"]; ok {
		t.Fatal("denied count exposed")
	}
	if _, ok := h.Informers.IndexedCount("secrets", ""); ok {
		t.Fatal("unexpected Secret index")
	}
}

func TestDashboardBudgetWithholdsHealth(t *testing.T) {
	h, _ := testHandler(t)
	p := runningPod("ns", "first")
	budget := newDashboardBudget(int64(p.Size()) + 1)
	calls := 0
	section := readRemoteSection(h, t.Context(), "remote", &auth.User{}, "pods", budget, foldPods, func(context.Context, metav1.ListOptions) ([]*corev1.Pod, string, error) {
		calls++
		return []*corev1.Pod{p}, "more", nil
	})
	if calls != 2 || section.value.summary.Total != 1 || section.coverage.Status != coveragePartial || section.cause != healthCauseBudget {
		t.Fatalf("partial page %+v calls=%d", section, calls)
	}
	o := fixtureOutcomes()
	o.pods.healthRead = listOutcome(section)
	if score, row := remoteHealth(o); score != nil || row.Status != coverageUnavailable {
		t.Fatalf("scored partial data: %+v %+v", score, row)
	}
	services := readRemoteSection(h, t.Context(), "remote", &auth.User{}, "services", budget, func(n *int, page []*corev1.Service) { *n += len(page) }, func(context.Context, metav1.ListOptions) ([]*corev1.Service, string, error) {
		t.Fatal("started a list after aggregate budget exhausted")
		return nil, "", nil
	})
	if services.coverage.Status != coverageUnavailable {
		t.Fatal(services.coverage)
	}
}

func TestDashboardStorageFoldParity(t *testing.T) {
	mode := storagev1.VolumeBindingWaitForFirstConsumer
	classes := []*storagev1.StorageClass{{ObjectMeta: metav1.ObjectMeta{Name: "delay", Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}}, VolumeBindingMode: &mode}}
	var claims []*corev1.PersistentVolumeClaim
	for _, name := range []*string{nil, new(""), new("delay"), new("now")} {
		for _, phase := range []corev1.PersistentVolumeClaimPhase{corev1.ClaimBound, corev1.ClaimPending} {
			for _, ann := range []map[string]string{nil, {"volume.kubernetes.io/selected-node": "x"}} {
				claims = append(claims, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Annotations: ann}, Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: name}, Status: corev1.PersistentVolumeClaimStatus{Phase: phase}})
			}
		}
	}
	var c pendingClaims
	var b bindingClasses
	foldClaims(&c, claims[:5])
	foldClaims(&c, claims[5:])
	foldClasses(&b, classes)
	if got, want := c.pending(b), countPendingPVCs(claims, classes); got != want {
		t.Fatalf("pending=%d want %d", got, want)
	}
}
