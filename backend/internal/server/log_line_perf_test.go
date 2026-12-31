package server

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"
)

func TestLogLineWire(t *testing.T) {
	for _, line := range []string{"", "a\nb\r\t", "\x00<foo> &\"\\", "🌐", "\xff"} {
		var old, now bytes.Buffer
		if err := json.NewEncoder(&old).Encode(map[string]any{"type": "log", "data": line}); err != nil {
			t.Fatal(err)
		}
		if err := json.NewEncoder(&now).Encode(logLineFrame{Data: line, Type: "log"}); err != nil || old.String() != now.String() {
			t.Fatalf("%q vs %q: %v", old.String(), now.String(), err)
		}
	}
}
func BenchmarkP3LogLine(b *testing.B) {
	line := "2026-01-02T10:20:30Z message <log> \"escaped\"\n"
	for _, kind := range []string{"map", "typed"} {
		b.Run(kind, func(b *testing.B) {
			enc := json.NewEncoder(io.Discard)
			for b.Loop() {
				var frame any
				if kind == "map" {
					frame = map[string]any{"type": "log", "data": line}
				} else {
					frame = logLineFrame{Data: line, Type: "log"}
				}
				if err := enc.Encode(frame); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
