package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

const projectionCanary = "LeftCanary49RightCanary83"

func assertProjectionClean(t *testing.T, sink string, data []byte) {
	t.Helper()
	// Check the two halves separately so writing only one chunk also fails.
	for _, fragment := range []string{projectionCanary[:12], projectionCanary[12:]} {
		if bytes.Contains(data, []byte(fragment)) {
			t.Fatalf("credential fragment in %s", sink)
		}
	}
}

func TestAIProjectionBoundaries(t *testing.T) {
	// Capture application diagnostics during projection as well as any errors
	// logged by the caller. Restore the standard logger's slog bridge too.
	var logs, metadata, provider, storage, export bytes.Buffer
	old, writer, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(old)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	browser := httptest.NewRecorder()
	delivered, blocked := 0, 0

	// In-memory consumers exercise the bytes available to future adapters.
	// Only successful evidence may become content. A rejection still reaches
	// diagnostics, where wrapping or formatting an error could leak raw data.
	record := func(e Evidence, err error) {
		t.Helper()
		if err != nil {
			blocked++
			slog.Warn("projection blocked", "error", err)
			if encErr := json.NewEncoder(&metadata).Encode(map[string]string{
				"reason": err.Error(), "detail": fmt.Sprintf("%#v", err),
			}); encErr != nil {
				t.Fatal(encErr)
			}
			if e.Available || len(e.Sanitized) != 0 {
				t.Fatal("blocked projection returned content")
			}
			return
		}
		if !e.Available || len(e.Sanitized) == 0 {
			t.Fatal("successful projection has no content")
		}
		delivered++
		if err := json.NewEncoder(&provider).Encode(map[string]string{"content": string(e.Sanitized)}); err != nil {
			t.Fatal(err)
		}
		if _, err := browser.Write(e.Sanitized); err != nil {
			t.Fatal(err)
		}
		storage.Write(e.Sanitized)
		// Export only public fields. The full evidence record contains
		// the authorization context used for subsequent access checks.
		if err := json.NewEncoder(&export).Encode(map[string]string{"id": e.ID, "text": string(e.Sanitized)}); err != nil {
			t.Fatal(err)
		}
	}

	pod := strings.ReplaceAll(projectionPod, "sentinel-do-not-send", projectionCanary)
	if strings.Count(pod, projectionCanary) != 2 {
		t.Fatal("expected one marker in the annotation and one in the environment")
	}
	record(Project(projectionFixture("balanced", "object", []byte(pod))))
	if delivered != 1 {
		t.Fatal("Pod with projectable status was blocked")
	}
	d, s := projectionFixture("balanced", "output", nil)
	const sessionMarker = "internal-test-session-id"
	d.Scope.SessionID, s.Scope.SessionID = sessionMarker, sessionMarker
	record(ProjectStream(d, s, [][]byte{[]byte("Rollout ready \xe2"), []byte("\x9c\x93")}))
	if delivered != 2 {
		t.Fatal("clean stream split inside a UTF-8 character was blocked")
	}

	// Use only one credential marker. At "Bea" | "rer ..." neither chunk
	// alone contains it. Other splits cut through the token itself.
	raw := []byte("Bearer " + projectionCanary)
	for i := 1; i < len(raw); i++ {
		record(ProjectStream(d, s, [][]byte{raw[:i], raw[i:]}))
	}
	if delivered != 2 || blocked != len(raw)-1 {
		t.Fatalf("delivered %d, blocked %d, want 2 and %d", delivered, blocked, len(raw)-1)
	}
	for name, body := range map[string][]byte{
		"provider": provider.Bytes(), "browser": browser.Body.Bytes(),
		"storage": storage.Bytes(), "export": export.Bytes(),
	} {
		if !bytes.Contains(body, []byte("Rollout ready ✓")) || !bytes.Contains(body, []byte("Running")) {
			t.Errorf("clean evidence missing from %s", name)
		}
		assertProjectionClean(t, name, body)
		if bytes.Contains(body, []byte(sessionMarker)) {
			t.Fatalf("server scope in %s", name)
		}
	}
	for name, body := range map[string][]byte{"logs": logs.Bytes(), "error metadata": metadata.Bytes()} {
		if bytes.Count(body, []byte("\n")) < blocked {
			t.Errorf("expected at least %d rejection records in %s", blocked, name)
		}
		assertProjectionClean(t, name, body)
	}
}

func FuzzAIProjectionJSON(f *testing.F) {
	f.Add(uint8(0), "null")
	f.Add(uint8(4), `{"records":[{"id":1}]}`)
	f.Add(uint8(63), "[]")
	f.Add(uint8(2), `{"unterminated":`)
	f.Add(uint8(1), "\"\xff\"")
	f.Fuzz(func(t *testing.T, depth uint8, extra string) {
		if len(extra) > 2048 {
			return
		}
		n := int(depth % 64)
		// Vary parser depth independently from the free-form JSON value.
		// Keep the marker in the input even when the value is malformed.
		raw := []byte(`{"apiVersion":"v1","kind":"Pod",
            "metadata":{"namespace":"dev","name":"web","uid":"uid1","annotations":{"note":"` + projectionCanary + `"}},
            "spec":{"containers":[{"name":"web","env":[{"name":"PASSWORD","value":"` + projectionCanary + `"}]}]},
            "status":{"phase":"Running","details":` + strings.Repeat(`{"items":[`, n) +
			`{"password":"` + projectionCanary + `","value":` + extra + `}` + strings.Repeat(`]}`, n) + `}}`)
		valid := utf8.Valid(raw) && json.Valid(raw)
		d, s := projectionFixture("extended", "object", raw)
		e, err := Project(d, s)
		if !valid && err == nil {
			t.Fatal("malformed object accepted")
		}
		if err != nil && (e.Available || len(e.Sanitized) != 0) {
			t.Fatal("blocked object returned content")
		}
		assertProjectionClean(t, "object content", e.Sanitized)
		wire, marshalErr := json.Marshal(e)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		assertProjectionClean(t, "evidence record", wire)
		assertProjectionClean(t, "object error", []byte(fmt.Sprintf("%v %#v", err, err)))
	})
}

func FuzzAIProjectionStream(f *testing.F) {
	f.Add("", []byte{34})
	f.Add("Metadata: healthy. Check for missing ConfigMaps or Secrets.\r", []byte{1, 28, 34})
	f.Add("Basic dTpw", []byte{0, 4, 2})
	f.Add(projectionCanary, []byte{7, 18})
	f.Add("diagnostic ✓", bytes.Repeat([]byte{1}, 80))
	f.Add("\xff", []byte{0, 2, 0, 4})
	f.Fuzz(func(t *testing.T, prefix string, sizes []byte) {
		if len(prefix) > 1024 || len(sizes) > 128 {
			return
		}
		rest := []byte(prefix + "\nAuthorization: Bearer " + projectionCanary)
		var chunks [][]byte
		for _, size := range sizes {
			if len(rest) == 0 {
				break
			}
			n := min(int(size), len(rest))
			chunks = append(chunks, rest[:n])
			rest = rest[n:]
		}
		if len(rest) > 0 {
			chunks = append(chunks, rest)
		}
		d, s := projectionFixture("balanced", "output", nil)
		e, err := ProjectStream(d, s, chunks)
		if err == nil || e.Available || len(e.Sanitized) != 0 {
			t.Fatal("fragmented credential was accepted or returned content")
		}
		assertProjectionClean(t, "stream error", []byte(fmt.Sprintf("%v %#v", err, err)))
		s.investigationAnswer = true
		e, err = ProjectStream(d, s, chunks)
		if err != nil && (e.Available || len(e.Sanitized) != 0) {
			t.Fatal("rejected answer returned content")
		}
		// A fuzzed prefix can itself contain arbitrary marker fragments.
		// On release require the exact redaction and no repeated value.
		if err == nil && (!e.Available || string(e.Sanitized) != prefix+"\n[Sensitive value removed]" ||
			bytes.Contains(e.Sanitized, []byte(projectionCanary))) {
			t.Fatal("answer leaked content or lost the safe prefix")
		}
		assertProjectionClean(t, "answer error", []byte(fmt.Sprintf("%v %#v", err, err)))
	})
}
