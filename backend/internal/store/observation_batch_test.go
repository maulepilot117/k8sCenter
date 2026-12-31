package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kubecenter/kubecenter/internal/seek"
)

func TestObservationBatchLockOrder(t *testing.T) {
	low, high := uuid.UUID{1}, uuid.UUID{2}
	items := []AssuranceObservation{{ID: high}, {ID: low}, {ID: high}}
	if order := observationOrder(items); !slices.Equal(order, []int{1, 0, 2}) {
		t.Fatalf("expected ascending locks and stable repeats, got %v", order)
	}
	slices.Reverse(items[:2])
	if order := observationOrder(items); !slices.Equal(order, []int{0, 1, 2}) {
		t.Fatalf("reordered findings changed lock order: %v", order)
	}
}

func TestObservationBatchOutcomesAndRetry(t *testing.T) {
	s, pool := newAssuranceStore(t)
	cluster, e := openFixture(t, s)
	e.ID[0] = 0
	live := mustOpen(t, s, e)
	e.ID = uuid.New()
	e.ID[0] = 255
	e.SubjectUID = "replacement"
	closed := mustOpen(t, s, e)
	mustResolve(t, s, closed.ID)
	now := time.Now()
	good := AssuranceObservation{ID: live.ID, Severity: AssuranceSeverityCritical}
	bad := AssuranceObservation{ID: closed.ID, Severity: AssuranceSeverityInfo}
	// json.Valid accepts an escaped NUL, but PostgreSQL JSONB rejects it.
	// The failed second statement must roll back the first update.
	bad.Detail = []byte(`{"value":"\u0000"}`)
	if _, err := s.ObserveExceptions(t.Context(), now, []AssuranceObservation{good, bad}); err == nil {
		t.Fatal("expected JSONB error")
	}

	bad.Detail = nil
	// Retry in reverse lock order. Outcomes must follow the caller's order,
	// including the invalid item that never reaches the database.
	results, err := s.ObserveExceptions(t.Context(), now, []AssuranceObservation{bad, {ID: uuid.New(), Severity: "invalid"}, good})
	if err != nil || len(results) != 3 || !errors.Is(results[0], ErrAssuranceExceptionNotOpen) || !errors.Is(results[1], ErrAssuranceObservationInvalid) || results[2] != nil {
		t.Fatal(results, err)
	}
	rows, err := s.ListOpenExceptions(t.Context(), cluster)
	if err != nil || len(rows) != 1 || rows[0].ObservationCount != 2 || rows[0].ID != live.ID {
		t.Fatal(rows, err)
	}
	if len(deliveriesFor(t, pool, live.ID)) != 1 || len(deliveriesFor(t, pool, closed.ID)) != 2 {
		t.Fatal("observation changed delivery intents")
	}
}

func TestScopedExceptionSeekAcrossTies(t *testing.T) {
	st, pool := newAssuranceStore(t)
	cluster := testOwnerID(t)
	policy := mustInsertPolicy(t, st, schedulePolicy(cluster, "ns", "name"))
	now := time.Now()
	expected := map[uuid.UUID]bool{}
	for i := range 20 {
		ns := "ns"
		if i%2 == 1 {
			ns = "denied"
		}
		id := mustInsertRawException(t, pool, rawException{clusterID: cluster, policyID: policy.ID, namespace: ns, name: "name", uid: uuid.NewString(), openedAt: now})
		if ns == "ns" {
			expected[id] = true
		}
	}
	q := AssuranceExceptionQuery{RestrictNamespaces: true, Namespaces: []string{"ns"}, Limit: 3, Cursor: &seek.Page{}}
	for {
		rows, _, err := st.ListExceptions(t.Context(), cluster, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if !expected[row.ID] {
				t.Fatal("unexpected or repeated row")
			}
			delete(expected, row.ID)
		}
		if q.Cursor.Next == "" {
			break
		}
		q.Cursor, err = seek.Parse(q.Cursor.Next, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(expected) != 0 {
		t.Fatal("skipped rows", len(expected))
	}
	// A revoked grant must clear any previous continuation and preserve
	// the store's empty-list contract without doing another SQL query.
	q.Namespaces = nil
	q.Cursor.Next = "stale"
	rows, total, err := (&BackupAssuranceStore{}).ListExceptions(t.Context(), cluster, q)
	if err != nil || rows == nil || len(rows) != 0 || total != 0 || q.Cursor.Next != "" {
		t.Fatalf("revoked page: %#v total=%d next=%q err=%v", rows, total, q.Cursor.Next, err)
	}
}

// A competing collector may resolve an exception between the inventory
// read and the observations. Both outcomes must keep the row closed and
// preserve exactly one delivery per transition.
func TestConcurrentCloseDuringObservationBatch(t *testing.T) {
	st, pool := newAssuranceStore(t)
	cluster, e := openFixture(t, st)
	first := mustOpen(t, st, e)
	e.ID = uuid.New()
	e.SubjectUID = "another"
	other := mustOpen(t, st, e)
	ctx := t.Context()
	resolved := make(chan error, 1)
	go func() {
		_, err := st.ResolveExceptionAndEnqueue(ctx, first.ID, time.Now(), AssuranceResolutionConditionCleared)
		resolved <- err
	}()
	result, err := st.ObserveExceptions(ctx, time.Now(), []AssuranceObservation{
		{ID: first.ID, Severity: AssuranceSeverityWarning},
		{ID: other.ID, Severity: AssuranceSeverityWarning},
	})
	if err := <-resolved; err != nil {
		t.Fatal(err)
	}
	if err != nil || len(result) != 2 || (result[0] != nil && !errors.Is(result[0], ErrAssuranceExceptionNotOpen)) || result[1] != nil {
		t.Fatal(result, err)
	}
	open, err := st.ListOpenExceptions(ctx, cluster)
	if err != nil || len(open) != 1 || open[0].ID != other.ID || open[0].ObservationCount != 2 {
		t.Fatal(open, err)
	}
	if len(deliveriesFor(t, pool, first.ID)) != 2 || len(deliveriesFor(t, pool, other.ID)) != 1 {
		t.Fatal("lost or duplicated transition")
	}
}
