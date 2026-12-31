package externalsecrets

import (
	"context"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
	"testing"
)

func TestIncompletePagePreservesPollState(t *testing.T) {
	for _, gvr := range []string{"externalsecrets", "secretstores", "clustersecretstores"} {
		t.Run(gvr, func(t *testing.T) {
			d := newEsoFakeDynClient()
			calls := 0
			d.PrependReactor("list", gvr, func(a ktesting.Action) (bool, runtime.Object, error) {
				calls++
				if calls == 2 {
					return true, nil, apierrors.NewResourceExpired("snapshot gone")
				}
				page := &unstructured.UnstructuredList{}
				page.SetContinue("more")
				page.Items = []unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"uid": "new", "name": "new"}}}}
				return true, page, nil
			})
			p := newPollerForTest()
			p.handler = &Handler{dynOverride: d, Logger: p.logger}
			p.seen["old"] = true
			p.prevBucket["old"] = bucketHealthy
			p.tick(t.Context())
			if calls != 2 || len(p.seen) != 1 || !p.seen["old"] || p.prevBucket["old"] != bucketHealthy {
				t.Fatalf("calls=%d state=%v", calls, p.seen)
			}
			for _, a := range d.Actions() {
				if a.GetResource().Resource == "secrets" {
					t.Fatal("unexpected Secret read")
				}
			}
		})
	}
}

func TestStartupWaitsForCompleteInventory(t *testing.T) {
	d := newEsoFakeDynClient()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fail := true
	d.PrependReactor("list", "secretstores", func(ktesting.Action) (bool, runtime.Object, error) {
		if fail {
			cancel()
			return true, nil, apierrors.NewResourceExpired("snapshot gone")
		}
		return false, nil, nil
	})
	d.PrependReactor("list", "externalsecrets", func(ktesting.Action) (bool, runtime.Object, error) {
		page := &unstructured.UnstructuredList{}
		page.Items = []unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"uid": "existing", "name": "existing", "namespace": "apps"}}}}
		return true, page, nil
	})
	p := newPollerForTest()
	p.handler = &Handler{dynOverride: d, Logger: p.logger}
	p.Start(ctx)
	if p.initialized || len(p.seen) != 0 {
		t.Fatal("incomplete startup initialized lifecycle events")
	}
	fail = false
	p.handler.InvalidateCache()
	p.tick(t.Context())
	if !p.initialized || !p.seen["existing"] {
		t.Fatal("first complete inventory did not seed state")
	}
	es := pollerES("new", StatusSynced)
	es.AlertOnLifecycle = boolPtr(true)
	if got := p.check(es); len(got) != 1 || got[0].Kind != EventFirstSynced {
		t.Fatal("new item missed after recovery")
	}
}
