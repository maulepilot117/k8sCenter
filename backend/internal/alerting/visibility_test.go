package alerting

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// visibilityHandler holds firing alerts in team-a, team-b and no namespace.
// The stub grants team-a only, and fails when err is set.
func visibilityHandler(t *testing.T, err error) (*Handler, *int) {
	t.Helper()
	store := NewMemoryStore()
	for i, ns := range []string{"team-a", "team-b", "", "team-b", "team-a"} {
		if e := store.Record(t.Context(), AlertEvent{
			Fingerprint: string(rune('a' + i)), Status: "firing", AlertName: "A", Namespace: ns,
		}); e != nil {
			t.Fatal(e)
		}
	}
	calls := 0
	return &Handler{
		Store:  store,
		Logger: slog.Default(),
		ReadableNamespaces: func(context.Context, *auth.User) ([]string, bool, error) {
			calls++
			return []string{"team-a"}, false, err
		},
	}, &calls
}

func alertNamespaces(t *testing.T, h http.HandlerFunc, url string, user *auth.User) (int, []string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	req = req.WithContext(auth.ContextWithUser(req.Context(), user))
	rr := httptest.NewRecorder()
	h(rr, req)
	if rr.Code != http.StatusOK {
		return rr.Code, nil
	}
	var body struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var events []AlertEvent
	if err := json.Unmarshal(body.Data, &events); err != nil {
		var page struct {
			Items []AlertEvent `json:"items"`
		}
		if err := json.Unmarshal(body.Data, &page); err != nil {
			t.Fatal(err)
		}
		events = page.Items
	}
	var out []string
	for _, e := range events {
		out = append(out, e.Namespace)
	}
	slices.Sort(out)
	return rr.Code, out
}

var (
	alertViewer = &auth.User{Username: "dev", KubernetesUsername: "dev"}
	alertAdmin  = &auth.User{Username: "root", KubernetesUsername: "root", Roles: []string{"admin"}}
)

func TestAlertsAreFilteredToReadableNamespaces(t *testing.T) {
	h, calls := visibilityHandler(t, nil)

	_, got := alertNamespaces(t, h.HandleListActive, "/alerts", alertViewer)
	if want := []string{"", "team-a", "team-a"}; !slices.Equal(got, want) {
		t.Errorf("active for a team-a viewer = %q; want %q", got, want)
	}
	_, got = alertNamespaces(t, h.HandleListHistory, "/alerts/history", alertViewer)
	if want := []string{"", "team-a", "team-a"}; !slices.Equal(got, want) {
		t.Errorf("history for a team-a viewer = %q; want %q", got, want)
	}

	// Filtered before paging: the first page of two is full of visible rows.
	_, got = alertNamespaces(t, h.HandleListHistory, "/alerts/history?limit=2", alertViewer)
	if len(got) != 2 || slices.Contains(got, "team-b") {
		t.Errorf("first page of 2 = %q; want two visible rows", got)
	}

	before := *calls
	_, got = alertNamespaces(t, h.HandleListActive, "/alerts", alertAdmin)
	if len(got) != 5 {
		t.Errorf("admin sees %d alerts; want all 5", len(got))
	}
	if *calls != before {
		t.Error("an admin's request ran the namespace check")
	}
}

func TestAlertsRefuseWhenAccessIsUnknown(t *testing.T) {
	h, _ := visibilityHandler(t, errors.New("apiserver down"))
	for _, url := range []string{"/alerts", "/alerts/history"} {
		hf := h.HandleListActive
		if url != "/alerts" {
			hf = h.HandleListHistory
		}
		if code, _ := alertNamespaces(t, hf, url, alertViewer); code != http.StatusInternalServerError {
			t.Errorf("%s with a failing check = %d; want 500", url, code)
		}
	}

	h.ReadableNamespaces = nil
	if code, _ := alertNamespaces(t, h.HandleListActive, "/alerts", alertViewer); code != http.StatusInternalServerError {
		t.Errorf("no check configured = %d; want 500, not every alert", code)
	}
}

// Paging the filtered history returns every visible event exactly once and
// none of the hidden ones, even when many events share a timestamp.
func TestHistoryPagesVisibleEventsExactlyOnce(t *testing.T) {
	s := NewMemoryStore()
	want := map[string]bool{}
	for i := range 25 {
		ns := []string{"team-a", "team-b", ""}[i%3]
		e := AlertEvent{Fingerprint: fmt.Sprintf("fp-%d", i), Status: "firing", AlertName: "A", Namespace: ns}
		if err := s.Record(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	// Same instant for every event, as a webhook batch or a coarse clock
	// gives, so paging has to break every tie.
	at := time.Now().UTC()
	for i := range s.history {
		s.history[i].ReceivedAt = at
	}
	visible := func(ns string) bool { return ns != "team-b" }
	all, _, err := s.List(context.Background(), ListOptions{Limit: 1000, Visible: visible})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		want[e.ID] = true
	}

	seen := map[string]int{}
	cursor := ""
	for range 100 {
		page, next, err := s.List(context.Background(), ListOptions{Limit: 2, Continue: cursor, Visible: visible})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page {
			if e.Namespace == "team-b" {
				t.Errorf("hidden event %s on a page", e.ID)
			}
			seen[e.ID]++
		}
		if next == "" {
			break
		}
		cursor = next
	}
	for id := range want {
		if seen[id] != 1 {
			t.Errorf("event %s seen %d times; want once", id, seen[id])
		}
	}
	if len(want) != 17 {
		t.Errorf("visible events = %d; want 17", len(want))
	}
}
