package certmanager

import (
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	"testing"
)

func TestCertificateExpiryRequiresCompleteInventory(t *testing.T) {
	d := newFakeCluster(true).dyn
	calls := 0
	d.PrependReactor("list", "certificates", func(a ktesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 2 {
			return true, nil, apierrors.NewResourceExpired("snapshot gone")
		}
		page := &unstructured.UnstructuredList{}
		if calls == 1 {
			page.SetContinue("more")
		}
		cert := expiringCert("tenant", "renewed", 70)
		cert.SetUID("same")
		page.Items = []unstructured.Unstructured{*cert}
		return true, page, nil
	})
	p := newPollerForTest()
	p.dedupe["same"] = thresholdCritical
	h := &Handler{Logger: p.logger}
	if data, err := h.listAll(t.Context(), d); err == nil || data != nil || calls != 2 {
		t.Fatalf("partial data=%v err=%v calls=%d", data, err, calls)
	}
	data, err := h.listAll(t.Context(), d)
	if err != nil || len(data.certificates) != 1 {
		t.Fatal(err)
	}
	if records := p.check(data.certificates[0]); len(records) != 0 || len(p.dedupe) != 0 {
		t.Fatalf("renewal: %v, state=%v", records, p.dedupe)
	}
}
