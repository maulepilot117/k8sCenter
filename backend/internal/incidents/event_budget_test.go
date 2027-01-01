package incidents

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

func mixedCaptureEvents() []corev1.Event {
	events := make([]corev1.Event, maxEventsPerCapture)
	for i := range events {
		message := strings.Repeat("Queued 界 <&> ", 1+(i*11)%55)
		events[i] = fuzzEvent(i, message, "Scheduled", "Pod", "web", "uid", "scheduler", int32(i+1), true)
	}
	events[0].InvolvedObject.Kind = "Secret"
	return events
}

func TestLargeCaptureBudgetParity(t *testing.T) {
	events := mixedCaptureEvents()
	tuples := []string{"z<>&", "a\x00b", "aa", "\xff\u2028"}
	sorted := slices.Clone(tuples)
	slices.Sort(sorted)
	wire, err := json.Marshal(sorted)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(wire)
	// Independent v1 encoding of the exact allowlist, newest first.
	rows := make([]eventSummary, len(events))
	for i, ev := range events {
		rows[len(events)-i-1] = eventSummary{
			Type: ev.Type, Reason: ev.Reason, Message: ev.Message, Count: ev.Count,
			FirstTimestamp: optionalTime(ev.FirstTimestamp.Time), LastTimestamp: optionalTime(ev.LastTimestamp.Time), EventTime: optionalTime(ev.EventTime.Time),
			InvolvedObject:  eventObjectRef{Kind: ev.InvolvedObject.Kind, Name: "web", UID: "uid"},
			SourceComponent: "scheduler",
		}
	}
	full, err := json.Marshal(eventListPayload{Events: rows, Observed: len(rows)})
	if err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{64, 4096, len(full) / 2, len(full) - 1, len(full), DefaultMaxBytes} {
		r, err := NewRedactor(limit)
		if err != nil {
			t.Fatal(err)
		}
		got := projectEvents(r, slices.Clone(events), tuples, false, false)
		n := len(rows)
		want := full
		for len(want) > limit && n > 0 {
			n /= 2
			want, err = json.Marshal(eventListPayload{Events: rows[:n], Observed: len(rows), Truncated: true})
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got.payload, want) || got.sizeCut != (n < len(rows)) || got.meta.Truncated != got.sizeCut ||
			!got.meta.SecretDerived || got.countCut || got.digest != hex.EncodeToString(sum[:]) || !slices.Equal(tuples, []string{"z<>&", "a\x00b", "aa", "\xff\u2028"}) {
			t.Fatalf("projection differed at budget %d (got %d bytes, expected %d)", limit, len(got.payload), len(want))
		}
	}
}

func TestLargeCaptureLateEncodingError(t *testing.T) {
	bad := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := []eventSummary{{Message: strings.Repeat("a", 64<<10)}, {EventTime: &bad}}
	if b, err := marshalEventList(eventListPayload{Events: rows}, 64<<10, DefaultMaxBytes); err == nil || b != nil {
		t.Fatal("partial event document returned on encoding failure")
	}
}

func TestCaptureSanitizeParity(t *testing.T) {
	// Exercise every pair of bytes between clean Unicode text. This
	// includes C0 and C1 controls and consecutive malformed sequences.
	for pair := range 1 << 16 {
		s := "界\t" + string([]byte{byte(pair >> 8), byte(pair & 255)}) + "\n字"
		clean := fuzzScrub(s)
		for _, bound := range []int{2, 5, 64} {
			got, changed, cut := sanitize(s, bound)
			if got != truncateRunes(clean, bound) || changed != (clean != s) || cut != (len(clean) > bound) {
				t.Fatalf("sanitizer mismatch for byte pair %04x at %d bytes", pair, bound)
			}
		}
	}
}

func BenchmarkIncidentProjectionStages(b *testing.B) {
	events := mixedCaptureEvents()
	b.Run("copySort", func(b *testing.B) {
		scratch := make([]corev1.Event, len(events))
		for b.Loop() {
			copy(scratch, events)
			newestEvents(scratch, len(scratch))
		}
	})
	events = newestEvents(events, len(events))
	for _, limit := range []int{4096, DefaultMaxBytes} {
		r, err := NewRedactor(limit)
		if err != nil {
			b.Fatal(err)
		}
		projected := projectEvents(r, events, nil, false, false)
		var payload eventListPayload
		if err := json.Unmarshal(projected.payload, &payload); err != nil {
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("sortedProjection/%d", limit), func(b *testing.B) {
			for b.Loop() {
				projectEvents(r, events, nil, false, false)
			}
		})
		b.Run(fmt.Sprintf("serialization/%d", limit), func(b *testing.B) {
			var minimum int
			for i := range payload.Events {
				minimum += eventJSONMinimum(&payload.Events[i])
			}
			for b.Loop() {
				out, err := marshalEventList(payload, minimum, limit)
				if err != nil || len(out) != len(projected.payload) {
					b.Fatal("serialization error")
				}
			}
		})
	}
}
