package eventwindow

import (
	"fmt"
	corev1 "k8s.io/api/core/v1"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStableWindow(t *testing.T) {
	for _, byName := range []bool{false, true} {
		for _, limit := range []int{0, 1, 17, 200} {
			w := New(limit, byName)
			var all []corev1.Event
			for i := range 1200 {
				var e corev1.Event
				e.Name = fmt.Sprint((i * 11) % 13)
				e.Message = fmt.Sprint(i)
				if i%4 != 0 {
					e.LastTimestamp.Time = time.Unix(int64((i*19)%23), 0)
				}
				all = append(all, e)
				w.Add(&e, e.LastTimestamp.Time)
				if len(w.slots) > limit {
					t.Fatal("retention bound exceeded")
				}
			}
			slices.SortStableFunc(all, func(a, b corev1.Event) int {
				if d := b.LastTimestamp.Time.Compare(a.LastTimestamp.Time); d != 0 {
					return d
				}
				if byName {
					return strings.Compare(a.Name, b.Name)
				}
				return 0
			})
			got := w.Events()
			if len(got) != limit {
				t.Fatal(len(got))
			}
			for i := range got {
				if got[i].Message != all[i].Message {
					t.Fatalf("byName=%t limit=%d index %d: got %s want %s", byName, limit, i, got[i].Message, all[i].Message)
				}
			}
		}
	}
}
