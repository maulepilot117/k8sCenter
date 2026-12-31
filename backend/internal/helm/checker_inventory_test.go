package helm

import (
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"strings"
	"testing"
)

func TestReaderInventoryUsesPrivateCacheAndRechecksAccess(t *testing.T) {
	api := &secretAPI{}
	api.secrets = append(api.secrets, apiSecret(t, "reader", "one", 1, "1", "1.0.0"), apiSecret(t, "reader", "two", 1, "1", "1.0.0"))
	h, cs := serveAPI(t, api)
	c := NewChecker(nil, nil, nil, cs, []string{"reader", ""}, quietLogger())
	for _, ns := range []string{"", "other"} {
		if _, err := c.readerReleases(t.Context(), ns); err == nil || len(api.verbs) != 0 {
			t.Fatalf("unexpected read %q", ns)
		}
	}
	check := func(want int) {
		t.Helper()
		api.bodies = 0
		rels, err := c.readerReleases(t.Context(), "reader")
		if err != nil || len(rels) != 2 || api.bodies != want {
			t.Fatalf("releases=%v err=%v bodies=%d want=%d", rels, err, api.bodies, want)
		}
	}
	check(2)
	check(0)
	if len(h.summaries.lru.Keys()) != 0 {
		t.Fatal("privileged result shared with interactive handler")
	}
	api.secrets[0] = apiSecret(t, "reader", "one", 2, "2", "1.1.0")
	api.failNamed = true
	if rels, err := c.readerReleases(t.Context(), "reader"); err == nil || rels != nil {
		t.Fatal("partial inventory", rels, err)
	}
	api.failNamed = false
	check(1)
	api.forbidden = true
	if rels, err := c.readerReleases(t.Context(), "reader"); !apierrors.IsForbidden(err) || rels != nil {
		t.Fatal("cached denial", rels, err)
	}
	for _, v := range api.verbs {
		if !strings.HasSuffix(v, "/namespaces/reader/secrets") {
			t.Fatal(v)
		}
	}
}
