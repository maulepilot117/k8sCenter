// Package eventwindow keeps the newest Kubernetes events across list pages.
package eventwindow

import (
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
)

// Window stores event values, not pointers that keep whole API pages alive.
// Only small slot indexes move when a newer event arrives.
type Window struct {
	limit  int
	byName bool
	slots  []entry
	order  []int
}
type entry struct {
	event corev1.Event
	at    time.Time
}

// New breaks timestamp ties by arrival order, or by name then arrival
// order when byName is true. The limit is an internal display cap.
func New(limit int, byName bool) Window { return Window{limit: limit, byName: byName} }

// Reserve sizes the first allocation from the actual page, never from an
// advertised total. Empty and small lists need no full-window allocation.
func (w *Window) Reserve(pageSize int) {
	if w.slots == nil && pageSize > 0 && w.limit > 0 {
		n := min(pageSize, w.limit)
		w.slots = make([]entry, 0, n)
		w.order = make([]int, 0, n)
	}
}

// Add accepts only events already matched to the target by the caller.
func (w *Window) Add(ev *corev1.Event, at time.Time) {
	n := len(w.order)
	before := func(i int) bool {
		other := &w.slots[w.order[i]]
		if cmp := at.Compare(other.at); cmp != 0 {
			return cmp > 0
		}
		return w.byName && ev.Name < other.event.Name
	}
	if w.limit <= 0 || n == w.limit && !before(n-1) {
		return
	}
	pos := sort.Search(n, before)
	var slot int
	if n < w.limit {
		slot = n
		w.slots = append(w.slots, entry{})
		w.order = append(w.order, 0)
	} else {
		slot = w.order[n-1]
	}
	w.slots[slot] = entry{event: *ev, at: at}
	copy(w.order[pos+1:], w.order[pos:])
	w.order[pos] = slot
}

// Events returns a private newest-first slice.
func (w *Window) Events() []corev1.Event {
	out := make([]corev1.Event, len(w.order))
	for i, j := range w.order {
		out[i] = w.slots[j].event
	}
	return out
}
