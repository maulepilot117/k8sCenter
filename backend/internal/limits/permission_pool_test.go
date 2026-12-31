package limits

import (
	"context"
	"errors"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
)

type splitGrants struct{ calls atomic.Int32 }

func (s *splitGrants) CanAccess(_ context.Context, _, _ string, _ []string, _, resource, namespace string) (bool, error) {
	s.calls.Add(1)
	switch namespace {
	case "quota":
		return resource == "resourcequotas", nil
	case "range":
		if resource == "resourcequotas" {
			return true, errors.New("throttled")
		}
		return true, nil
	}
	return false, nil
}
func TestNamespaceChecksIndependentAndOrdered(t *testing.T) {
	checker := &splitGrants{}
	h := NewHandler(nil, checker, slog.Default())
	entries := []NamespaceSummary{}
	for _, ns := range []string{"range", "none", "quota", "range"} {
		entries = append(entries, NamespaceSummary{Namespace: ns, HasQuota: true, HasLimitRange: true, QuotaCount: 2, LimitRangeCount: 3, CPUUsedPercent: 98, HighestUtilization: 98, Status: ThresholdCritical})
	}
	got := h.filterByRBAC(t.Context(), &auth.User{}, entries)
	if len(got) != 3 || got[0].Namespace != "range" || got[1].Namespace != "quota" || got[2] != got[0] || checker.calls.Load() != 6 {
		t.Fatalf("out=%+v checks=%d", got, checker.calls.Load())
	}
	if got[0].HasQuota || got[0].QuotaCount != 0 || got[0].CPUUsedPercent != 0 || got[0].HighestUtilization != 0 || got[0].LimitRangeCount != 3 || got[1].HasLimitRange || got[1].LimitRangeCount != 0 || got[1].CPUUsedPercent != 98 {
		t.Fatalf("permission leak: %+v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := h.filterByRBAC(ctx, &auth.User{}, entries); len(got) != 0 || checker.calls.Load() != 6 {
		t.Fatal("cancelled work executed")
	}
}

func TestLimitsFilterBothLocalSurfaces(t *testing.T) {
	for _, ns := range []string{"quota", "range"} {
		t.Run(ns, func(t *testing.T) {
			meta := metav1.ObjectMeta{Namespace: ns, Name: "fixture"}
			src := newTestInformerSource([]*corev1.ResourceQuota{{ObjectMeta: meta}}, []*corev1.LimitRange{{ObjectMeta: meta}})
			h := NewHandler(src, &splitGrants{}, slog.Default())
			onlyHidden := NamespaceSummary{Namespace: ns, HasQuota: ns == "range", HasLimitRange: ns == "quota"}
			if got := h.filterByRBAC(t.Context(), &auth.User{}, []NamespaceSummary{onlyHidden}); len(got) != 0 {
				t.Errorf("hidden resource disclosed via empty row: %+v", got)
			}
			rr := doLimits(t, "local", h.HandleGetNamespace, map[string]string{"namespace": ns})
			detail := decodeData[NamespaceLimits](t, rr)
			if rr.Code != 200 || (len(detail.Quotas) > 0) != (ns == "quota") || (len(detail.LimitRanges) > 0) != (ns == "range") {
				t.Fatalf("wrong detail: %d %+v", rr.Code, detail)
			}
		})
	}
}
