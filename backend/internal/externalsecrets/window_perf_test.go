package externalsecrets

import (
	"fmt"
	"github.com/kubecenter/kubecenter/internal/eventwindow"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
	"time"
)

func BenchmarkP3EvidenceWindow(b *testing.B) {
	events := make([]corev1.Event, 1000)
	for i := range events {
		events[i].Name = fmt.Sprint(i)
		events[i].LastTimestamp = metav1.NewTime(time.Unix(int64(i*619%97), 0))
		if i%7 != 0 {
			events[i].InvolvedObject.UID = "target"
		}
	}
	for b.Loop() {
		window := eventwindow.New(200, true)
		window.Reserve(200)
		for i := range events {
			ev := &events[i]
			if ev.InvolvedObject.UID == "target" {
				window.Add(ev, eventLastSeen(ev))
			}
		}
		if len(window.Events()) != 200 {
			b.Fatal("missing data")
		}
	}
}
