package incidents

import (
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestProjectionDigestParity(t *testing.T) {
	r, err := NewRedactor(4096)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range [][]string{nil, {}} {
		if got := projectEvents(r, nil, input, false, false).digest; got != "74234e98afe7498fb5daf1f36ac2d78acc339464f950703b8c019892f982b90b" {
			t.Fatalf("empty digest: %s", got)
		}
	}
	tuples := []string{"z", "a"}
	projectEvents(r, nil, tuples, false, false)
	if !slices.Equal(tuples, []string{"z", "a"}) {
		t.Fatal("changed caller order")
	}
	ev := corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("界", 130)}, Count: -12, LastTimestamp: metav1.NewTime(time.Unix(0, 123))}
	if eventTuple(&ev) != "\x00"+ev.Name+"\x00-12\x001970-01-01T00:00:00.000000123Z" {
		t.Fatal("changed tuple encoding")
	}
}
