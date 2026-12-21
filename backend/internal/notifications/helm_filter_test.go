package notifications

// helm_filter_test.go — the feed's filter for Helm rows. Helm update alerts
// go to the release list's audience: admins, and users who can list Secrets
// in the release's namespace on the local cluster. Remote rows are
// admin-only, and a failed visibility check hides every Helm row.

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
)

type fakeHelmVisibility struct {
	allowed    []string
	admin      bool
	err        error
	calls      int
	candidates []string
}

func (f *fakeHelmVisibility) SecretNamespaces(_ context.Context, _ *auth.User, candidates []string) ([]string, bool, error) {
	f.calls++
	f.candidates = candidates
	return f.allowed, f.admin, f.err
}

func TestSourceValid_Helm(t *testing.T) {
	if SourceHelm != "helm" || !SourceHelm.Valid() || !SourceHelm.Dispatchable() {
		t.Fatalf("SourceHelm = %q, Valid %v, Dispatchable %v; want a valid rule-editor source named helm",
			SourceHelm, SourceHelm.Valid(), SourceHelm.Dispatchable())
	}
}

func TestHelmScope(t *testing.T) {
	h := rubrikHandler(nil)
	var calls int
	cands := candidatesOf([]string{"a", "b"}, nil, &calls)

	if got := h.helmScopeFrom(t.Context(), rubrikAdmin, cands); !got.All {
		t.Errorf("admin scope = %+v, want every Helm row", got)
	}
	if got := h.helmScopeFrom(t.Context(), rubrikReader, cands); got.All || len(got.Namespaces) != 0 {
		t.Errorf("no provider: scope = %+v, want no Helm row", got)
	}

	p := &fakeHelmVisibility{allowed: []string{"a"}}
	h.Helm = p
	if got := h.helmScopeFrom(t.Context(), rubrikReader, cands); got.All || !slices.Equal(got.Namespaces, []string{"a"}) {
		t.Errorf("scope = %+v, want namespace a only", got)
	}
	if !slices.Equal(p.candidates, []string{"a", "b"}) {
		t.Errorf("provider asked about %v, want the feed's candidates", p.candidates)
	}

	for name, bad := range map[string]*fakeHelmVisibility{
		"provider error": {err: errors.New("SAR failed")},
		"admin claim":    {allowed: []string{"a"}, admin: true},
	} {
		h.Helm = bad
		if got := h.helmScopeFrom(t.Context(), rubrikReader, cands); got.All || len(got.Namespaces) != 0 {
			t.Errorf("%s: scope = %+v, want no Helm row (fail closed)", name, got)
		}
	}
	h.Helm = &fakeHelmVisibility{allowed: []string{"a"}}
	if got := h.helmScopeFrom(t.Context(), rubrikReader, candidatesOf(nil, errors.New("db down"), &calls)); len(got.Namespaces) != 0 {
		t.Errorf("candidate error: scope = %+v, want no Helm row", got)
	}
}

func TestFeed_HelmRowsBySecretAccess(t *testing.T) {
	s := testNotifStore(t)
	since := time.Now().Add(-time.Minute)
	nsA, nsB := uniqueName(t), uniqueName(t)
	insert := func(ns, cluster string) string {
		n := baseNotification(t)
		n.Source, n.Severity, n.ResourceKind, n.ResourceNS, n.ClusterID = SourceHelm, SeverityInfo, "HelmRelease", ns, cluster
		return mustInsert(t, s, n)
	}
	localA := insert(nsA, "")
	localA2 := insert(nsA, k8s.LocalClusterID)
	localB := insert(nsB, "")
	remoteA := insert(nsA, "remote-1")

	cands, err := s.HelmFeedNamespaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cands, nsA) || !slices.Contains(cands, nsB) {
		t.Fatalf("HelmFeedNamespaces = %v, want both %s and %s", cands, nsA, nsB)
	}

	listed := func(scope HelmScope) map[string]bool {
		t.Helper()
		got, _, err := s.ListNotifications(t.Context(), ListOpts{
			UserID: "u", Helm: scope, Source: SourceHelm, Since: since, Limit: 500,
		})
		if err != nil {
			t.Fatalf("ListNotifications: %v", err)
		}
		ids := map[string]bool{}
		for _, n := range got {
			ids[n.ID] = true
		}
		return ids
	}

	// A non-admin who can list Secrets in a but not b.
	h := rubrikHandler(&fakeRubrikVisibility{})
	h.Helm = &fakeHelmVisibility{allowed: []string{nsA}}
	reader := h.helmScopeFrom(t.Context(), rubrikReader, s.HelmFeedNamespaces)
	got := listed(reader)
	for id, want := range map[string]bool{localA: true, localA2: true, localB: false, remoteA: false} {
		if got[id] != want {
			t.Errorf("reader: row %s listed=%v, want %v", id, got[id], want)
		}
	}

	// Unread count agrees with the list.
	base, err := s.UnreadCount(t.Context(), "u-"+nsA, FeedScope{})
	if err != nil {
		t.Fatal(err)
	}
	with, err := s.UnreadCount(t.Context(), "u-"+nsA, FeedScope{Helm: HelmScope{Namespaces: []string{nsA}}})
	if err != nil {
		t.Fatal(err)
	}
	if with-base != 2 {
		t.Errorf("unread count with namespace a is %d more than without, want 2", with-base)
	}

	// An admin sees every Helm row, remote included.
	got = listed(h.helmScopeFrom(t.Context(), rubrikAdmin, s.HelmFeedNamespaces))
	for _, id := range []string{localA, localA2, localB, remoteA} {
		if !got[id] {
			t.Errorf("admin: row %s not listed", id)
		}
	}

	// A failing provider hides them all.
	h.Helm = &fakeHelmVisibility{err: errors.New("SAR failed")}
	if got = listed(h.helmScopeFrom(t.Context(), rubrikReader, s.HelmFeedNamespaces)); len(got) != 0 {
		t.Errorf("provider error: listed %v, want none", got)
	}
}

// A non-admin cannot mark a Helm row read outside their scope, one at a
// time or all at once.
func TestMarkRead_HelmScope(t *testing.T) {
	s := testNotifStore(t)
	nsA, nsB := uniqueName(t), uniqueName(t)
	insert := func(ns string) string {
		n := baseNotification(t)
		n.Source, n.Severity, n.ResourceNS = SourceHelm, SeverityInfo, ns
		return mustInsert(t, s, n)
	}
	visible, hidden := insert(nsA), insert(nsB)
	scope := HelmScope{Namespaces: []string{nsA}}

	reader := uniqueName(t)
	for _, id := range []string{visible, hidden} {
		if err := s.MarkRead(t.Context(), reader, id, RubrikScope{}, scope, ""); err != nil {
			t.Fatalf("MarkRead %s: %v", id, err)
		}
	}
	if read := readIDs(t, s, reader, visible, hidden); !read[visible] || read[hidden] {
		t.Errorf("mark-read: read = %v, want only the visible row", read)
	}

	all := uniqueName(t)
	if err := s.MarkAllRead(t.Context(), all, RubrikScope{}, scope, ""); err != nil {
		t.Fatal(err)
	}
	if read := readIDs(t, s, all, visible, hidden); !read[visible] || read[hidden] {
		t.Errorf("mark-all-read: read = %v, want only the visible row", read)
	}
}
