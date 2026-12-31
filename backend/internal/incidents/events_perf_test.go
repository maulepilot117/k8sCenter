package incidents

import (
	"fmt"
	"github.com/kubecenter/kubecenter/internal/eventwindow"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"strings"
	"testing"
	"time"
)

func stormFixture(n int) []corev1.Event {
	out := make([]corev1.Event, n)
	for i := range out {
		out[i].Name = fmt.Sprint(i)
		out[i].ResourceVersion = fmt.Sprint(i)
		out[i].LastTimestamp = metav1.NewTime(time.Unix(int64((i*7937)%197), 0))
		out[i].Message = strings.Repeat("a<&>", 64)
	}
	return out
}
func BenchmarkP3EventWindow(b *testing.B) {
	events := stormFixture(5000)
	for b.Loop() {
		window := eventwindow.New(200, false)
		window.Reserve(200)
		for i := range events {
			window.Add(&events[i], eventObservedAt(&events[i]))
		}
		if len(window.Events()) != 200 {
			b.Fatal("cut")
		}
	}
}
func BenchmarkP3EventProjection(b *testing.B) {
	for _, budget := range []int{4096, DefaultMaxBytes} {
		b.Run(fmt.Sprint(budget), func(b *testing.B) {
			r, err := NewRedactor(budget)
			if err != nil {
				b.Fatal(err)
			}
			events := stormFixture(200)
			for b.Loop() {
				if got := projectEvents(r, events, nil, false, false); len(got.payload) > budget {
					b.Fatal(len(got.payload))
				}
			}
		})
	}
}
