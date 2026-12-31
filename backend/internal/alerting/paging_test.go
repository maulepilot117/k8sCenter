package alerting

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Readers may block on visibility. Writers must still be able to append
// and prune, and neither may change the page already being filtered.
func TestHistoryVisibilityUsesStableSnapshot(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	for _, ns := range []string{"a", "b", "a"} {
		if err := s.Record(ctx, AlertEvent{Namespace: ns, AlertName: "DiskError"}); err != nil {
			t.Fatal(err)
		}
	}
	checked := false
	page, _, err := s.List(ctx, ListOptions{AlertName: "ERROR", Visible: func(ns string) bool {
		if !checked {
			checked = true
			if !s.mu.TryLock() {
				t.Fatal("visibility ran under read lock")
			}
			s.mu.Unlock()
			if _, err := s.Prune(ctx, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if err := s.Record(ctx, AlertEvent{Namespace: "a", AlertName: "DiskError"}); err != nil {
				t.Fatal(err)
			}
		}
		return ns == "a"
	}})
	if err != nil || len(page) != 2 || page[0].ID != "alert-3" || page[1].ID != "alert-1" {
		t.Fatal(page, err)
	}
}

type pagedRules struct {
	*fakeClients
	dynamic.NamespaceableResourceInterface
	t       *testing.T
	calls   int
	failure error
}

func (c *pagedRules) DynamicClientForCluster(_ context.Context, _, user string, groups []string) (dynamic.Interface, error) {
	if user != "alice" || len(groups) != 1 || groups[0] != "ops" {
		c.t.Fatal("wrong identity")
	}
	return c, nil
}
func (c *pagedRules) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	if gvr != prometheusRuleGVR {
		c.t.Fatal(gvr)
	}
	return c
}
func (c *pagedRules) Namespace(ns string) dynamic.ResourceInterface {
	if ns != "team-a" {
		c.t.Fatal(ns)
	}
	return c
}
func (c *pagedRules) List(_ context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	c.calls++
	if o.LabelSelector != managedByLabel+"="+managedByValue || o.Limit == 0 || c.calls > 2 {
		c.t.Fatal(o)
	}
	page := &unstructured.UnstructuredList{}
	if c.calls == 1 {
		if o.Continue != "" {
			c.t.Fatal(o)
		}
		page.SetContinue("opaque")
	} else {
		if o.Continue != "opaque" {
			c.t.Fatal(o)
		}
		if c.failure != nil {
			return nil, c.failure
		}
	}
	page.Items = []unstructured.Unstructured{{Object: map[string]any{"spec": map[string]any{"groups": []any{
		map[string]any{"rules": []any{1, 2}}, map[string]any{"rules": []any{3}},
	}}}}}
	return page, nil
}
func TestRulePagesPreserveScopeAndDiscardPartialResults(t *testing.T) {
	for _, failure := range []error{nil, errors.New("denied")} {
		client := &pagedRules{t: t, failure: failure}
		m := NewRulesManager(client, nil, nil)
		m.localInstalled = true
		m.localNextCheck = time.Now().Add(time.Hour)
		rows, err := m.List(t.Context(), "alice", []string{"ops"}, "team-a")
		if !errors.Is(err, failure) || client.calls != 2 {
			t.Fatal(client.calls, err)
		}
		if failure == nil {
			if len(rows) != 2 || rows[1].RulesCount != 3 {
				t.Fatal(rows)
			}
		} else if rows != nil {
			t.Fatal("returned partial data")
		}
	}
}
