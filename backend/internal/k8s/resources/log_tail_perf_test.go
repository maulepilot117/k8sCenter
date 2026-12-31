package resources

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func BenchmarkP4Tail(b *testing.B) {
	for _, n := range []int{0, 1, 5, 500, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			h := logsHandler(b, http.StatusOK, strings.Repeat("one log message\n", n))
			req := podLogsRequest(fmt.Sprintf("tailLines=%d", n))
			b.ReportAllocs()
			for b.Loop() {
				w := httptest.NewRecorder()
				h.HandlePodLogs(w, req)
				if w.Code != http.StatusOK {
					b.Fatal(w.Code)
				}
			}
		})
	}
}

func TestP4LogTail(t *testing.T) {
	for _, tc := range []struct {
		body, lines string
		count       int
		truncated   bool
	}{
		{"", "null", 0, false},
		{"\r\n\nlast", `["","","last"]`, 3, false},
		{strings.Repeat("x\n", 16) + "last", `[` + strings.Repeat(`"x",`, 16) + `"last"]`, 17, false},
		{"a\nb\n", `["a","b"]`, 2, false},
		{"first\n" + strings.Repeat("x", 2*1024*1024), `["first"]`, 1, true},
	} {
		h := logsHandler(t, http.StatusOK, tc.body)
		w := httptest.NewRecorder()
		h.HandlePodLogs(w, podLogsRequest("tailLines=10001"))
		var got struct {
			Data struct {
				Lines     json.RawMessage
				Count     int
				Truncated bool
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if string(got.Data.Lines) != tc.lines || got.Data.Count != tc.count || got.Data.Truncated != tc.truncated {
			t.Fatalf("unexpected log response %.180s", w.Body.String())
		}
	}
}
