package alerting

import (
	"context"
	"errors"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// seedStore records a firing AlertEvent into s and panics on error.
func seedStore(s *MemoryStore, events ...AlertEvent) {
	for _, e := range events {
		if err := s.Record(context.Background(), e); err != nil {
			panic(err)
		}
	}
}

func TestActiveAlertCountsExcluding(t *testing.T) {
	tests := []struct {
		name         string
		events       []AlertEvent
		exclude      []string
		wantActive   int
		wantCritical int
	}{
		{
			name: "watchdog plus one critical - watchdog excluded",
			events: []AlertEvent{
				{Fingerprint: "fp-watchdog", Status: "firing", AlertName: "Watchdog", Severity: "none"},
				{Fingerprint: "fp-crit", Status: "firing", AlertName: "NodeNotReady", Severity: "critical"},
			},
			exclude:      []string{"Watchdog"},
			wantActive:   1,
			wantCritical: 1,
		},
		{
			name: "DeadMansSwitch excluded when passed",
			events: []AlertEvent{
				{Fingerprint: "fp-dms", Status: "firing", AlertName: "DeadMansSwitch", Severity: "none"},
				{Fingerprint: "fp-warn", Status: "firing", AlertName: "HighMemory", Severity: "warning"},
			},
			exclude:      []string{"DeadMansSwitch"},
			wantActive:   1,
			wantCritical: 0,
		},
		{
			name: "no exclusions - same result as ActiveAlertCounts",
			events: []AlertEvent{
				{Fingerprint: "fp1", Status: "firing", AlertName: "Watchdog", Severity: "none"},
				{Fingerprint: "fp2", Status: "firing", AlertName: "NodeNotReady", Severity: "critical"},
				{Fingerprint: "fp3", Status: "firing", AlertName: "HighMemory", Severity: "warning"},
			},
			exclude:      nil,
			wantActive:   3,
			wantCritical: 1,
		},
		{
			name:         "empty store returns zero counts without error",
			events:       nil,
			exclude:      []string{"Watchdog", "DeadMansSwitch"},
			wantActive:   0,
			wantCritical: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryStore()
			if len(tc.events) > 0 {
				seedStore(store, tc.events...)
			}
			adapter := &AlertCountAdapter{Store: store}

			gotActive, gotCritical, err := adapter.ActiveAlertCountsExcluding(adminCtx(), tc.exclude...)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotActive != tc.wantActive {
				t.Errorf("active: got %d, want %d", gotActive, tc.wantActive)
			}
			if gotCritical != tc.wantCritical {
				t.Errorf("critical: got %d, want %d", gotCritical, tc.wantCritical)
			}
		})
	}
}

// TestActiveAlertCountsExcluding_MatchesActiveAlertCounts verifies that passing
// no exclusions produces the same result as the unfiltered ActiveAlertCounts method.
func TestActiveAlertCountsExcluding_MatchesActiveAlertCounts(t *testing.T) {
	store := NewMemoryStore()
	seedStore(store,
		AlertEvent{Fingerprint: "fp1", Status: "firing", AlertName: "Watchdog", Severity: "none"},
		AlertEvent{Fingerprint: "fp2", Status: "firing", AlertName: "NodeNotReady", Severity: "critical"},
		AlertEvent{Fingerprint: "fp3", Status: "firing", AlertName: "HighMemory", Severity: "warning"},
	)
	adapter := &AlertCountAdapter{Store: store}

	baseActive, baseCritical, err := adapter.ActiveAlertCounts(adminCtx())
	if err != nil {
		t.Fatalf("ActiveAlertCounts error: %v", err)
	}

	exclActive, exclCritical, err := adapter.ActiveAlertCountsExcluding(adminCtx())
	if err != nil {
		t.Fatalf("ActiveAlertCountsExcluding error: %v", err)
	}

	if baseActive != exclActive || baseCritical != exclCritical {
		t.Errorf("mismatch: ActiveAlertCounts=(%d,%d), ActiveAlertCountsExcluding(no args)=(%d,%d)",
			baseActive, baseCritical, exclActive, exclCritical)
	}
}

// adminCtx is a request context signed in as an admin, who sees every alert.
func adminCtx() context.Context {
	return auth.ContextWithUser(context.Background(), alertAdmin)
}

// A dashboard count must not reveal alerts the user's GET /alerts hides.
func TestActiveAlertCounts_CountOnlyVisibleNamespaces(t *testing.T) {
	store := NewMemoryStore()
	seedStore(store,
		AlertEvent{Fingerprint: "a", Status: "firing", AlertName: "A", Namespace: "team-a", Severity: "critical"},
		AlertEvent{Fingerprint: "b", Status: "firing", AlertName: "B", Namespace: "team-b", Severity: "critical"},
		AlertEvent{Fingerprint: "n", Status: "firing", AlertName: "NodeDown", Severity: "warning"},
	)
	adapter := &AlertCountAdapter{
		Store: store,
		ReadableNamespaces: func(context.Context, *auth.User) ([]string, bool, error) {
			return []string{"team-a"}, false, nil
		},
	}
	ctx := auth.ContextWithUser(context.Background(), alertViewer)
	active, critical, err := adapter.ActiveAlertCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if active != 2 || critical != 1 {
		t.Errorf("viewer counts = (%d,%d); want (2,1): team-a plus the namespace-less alert", active, critical)
	}

	if active, _, _ := adapter.ActiveAlertCounts(adminCtx()); active != 3 {
		t.Errorf("admin active = %d; want 3", active)
	}
}

// Without a user, or when access cannot be resolved, the counts fail rather
// than fall back to every namespace.
func TestActiveAlertCounts_FailClosed(t *testing.T) {
	store := NewMemoryStore()
	seedStore(store, AlertEvent{Fingerprint: "a", Status: "firing", AlertName: "A", Namespace: "team-a"})
	broken := &AlertCountAdapter{
		Store: store,
		ReadableNamespaces: func(context.Context, *auth.User) ([]string, bool, error) {
			return nil, false, errors.New("rbac down")
		},
	}
	viewer := auth.ContextWithUser(context.Background(), alertViewer)
	for name, run := range map[string]func() error{
		"no user":        func() error { _, _, err := broken.ActiveAlertCounts(context.Background()); return err },
		"check fails":    func() error { _, _, err := broken.ActiveAlertCounts(viewer); return err },
		"no check wired": func() error { _, _, err := (&AlertCountAdapter{Store: store}).ActiveAlertCounts(viewer); return err },
	} {
		if run() == nil {
			t.Errorf("%s: got counts; want an error", name)
		}
	}
}
