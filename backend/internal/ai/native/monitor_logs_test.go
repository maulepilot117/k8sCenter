package native

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestMonitorLogs(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	rule := contract.CollectionRule{MaxLines: 200, MaxBytes: 4096, SampleEvery: 2}
	line := func(ts time.Time, msg string) string { return fmt.Sprintf("%s %s\n", ts.Format(time.RFC3339Nano), msg) }
	body := line(start.Add(-1), "error") + line(start, "ERROR token") + line(start, "panic") + line(start, "ERROR token") + line(start, "ok") + line(end, "error")
	got, err := SummarizeLogs([]byte(body), rule, start, end)
	if err != nil || got != (contract.WindowSummary{Lines: 2, Errors: 1, Bytes: len(body)}) {
		t.Fatalf("sampling: %+v %v", got, err)
	}
	if _, err = SummarizeLogs([]byte("bad timestamp\n"), rule, start, end); err == nil {
		t.Fatal("malformed entry accepted")
	}
	partial := line(start, "ok") + strings.TrimSuffix(line(start, "fatal"), "\n")
	got, err = SummarizeLogs([]byte(partial), rule, start, end)
	if err != nil || got != (contract.WindowSummary{Lines: 1, Bytes: len(partial), Truncated: true}) {
		t.Fatalf("partial record: %+v %v", got, err)
	}
	rule.SampleEvery = 1
	shared := line(start, "error") + line(start, "ok") + line(start, "error") + line(start.Add(1), "error")
	got, err = SummarizeLogs([]byte(shared), rule, start, end)
	if err != nil || got != (contract.WindowSummary{Lines: 3, Errors: 2, Bytes: len(shared)}) {
		t.Fatalf("shared timestamp and repeated messages: %+v %v", got, err)
	}
	flood := strings.Repeat(line(start, "a"), 500)
	got, err = SummarizeLogs([]byte(flood), rule, start, end)
	if err != nil || !got.Truncated || got.Lines != 1 || got.Bytes != rule.MaxBytes {
		t.Fatalf("byte cap: %+v %v", got, err)
	}
	rule.MaxLines = 1
	got, err = SummarizeLogs([]byte(line(start, "panic")+line(start, "another")), rule, start, end)
	if err != nil || !got.Truncated || got.Lines != 1 || got.Errors != 1 {
		t.Fatalf("line cap: %+v %v", got, err)
	}
}
