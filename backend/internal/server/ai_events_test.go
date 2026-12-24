package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// A disconnect in the middle of a code point cannot acknowledge the line.
type cutAnswer struct{ *httptest.ResponseRecorder }

func (w cutAnswer) Write(b []byte) (int, error) {
	if at := bytes.Index(b, []byte("界")); at >= 0 {
		n, _ := w.ResponseRecorder.Write(b[:at+1])
		return n, io.ErrUnexpectedEOF
	}
	return w.ResponseRecorder.Write(b)
}

func TestAIEventCursor(t *testing.T) {
	cursor := strings.Repeat("a", 64)
	const job = "a4018f37-bf15-4587-9c6a-c36fc74c5d46"
	frames := []contract.AnswerEvent{
		{JobID: job, Cursor: cursor, Sequence: 1, Kind: "state", Payload: &contract.AnswerPayload{State: "running"}},
		{JobID: job, Cursor: cursor, Sequence: 2, Kind: "delta", Payload: &contract.AnswerPayload{Text: "世界"}},
		{JobID: job, Cursor: cursor, Sequence: 3, Kind: "terminal", Payload: &contract.AnswerPayload{State: "complete"}},
	}
	revoked := false
	reads := 0
	read := func(ctx context.Context, after int64, scope string) (contract.AnswerEvent, bool, error) {
		reads++
		if revoked {
			return contract.AnswerEvent{}, false, contract.ErrNoJob
		}
		if after > 3 || after > 0 && scope != cursor {
			return contract.AnswerEvent{}, false, contract.ErrCursorExpired
		}
		if after == 3 {
			return contract.AnswerEvent{}, true, nil
		}
		return frames[after], false, nil
	}
	run := func(after, token string, cut bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/events?after="+after, nil)
		if token != "" {
			req.Header.Set("X-AI-Cursor", token)
		}
		rec := httptest.NewRecorder()
		var w http.ResponseWriter = rec
		if cut {
			w = cutAnswer{rec}
		}
		streamAIEvents(w, req, read)
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Error("cacheable stream")
		}
		return rec
	}
	partial := run("0", "", true)
	if partial.Code != 200 || bytes.Count(partial.Body.Bytes(), []byte{'\n'}) != 1 || !bytes.HasSuffix(partial.Body.Bytes(), []byte{0xe7}) {
		t.Fatalf("cut: %d %q", partial.Code, partial.Body.Bytes())
	}
	data := partial.Body.String()
	resume := run("1", cursor, false)
	if again := run("1", cursor, false); again.Body.String() != resume.Body.String() {
		t.Fatal("unstable replay")
	}
	var ids []int64
	for _, line := range strings.Split(strings.TrimSuffix(data[:strings.IndexByte(data, '\n')+1]+resume.Body.String(), "\n"), "\n") {
		var e contract.AnswerEvent
		if err := json.Unmarshal([]byte(line), &e); err != nil || e.Sequence == 2 && e.Payload.Text != "世界" {
			t.Fatal("invalid line", line)
		}
		ids = append(ids, e.Sequence)
	}
	if !slices.Equal(ids, []int64{1, 2, 3}) || reads != 8 {
		t.Fatal(ids, reads)
	}
	if rec := run("3", cursor, false); rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatal("did not finish")
	}
	for _, bad := range [][2]string{{"7", cursor}, {"2", strings.Repeat("b", 64)}, {"1", ""}} {
		rec := run(bad[0], bad[1], false)
		if rec.Code != 409 || !strings.Contains(rec.Body.String(), "cursor_expired") {
			t.Fatalf("gap %d %s", rec.Code, rec.Body.String())
		}
	}
	for _, n := range []string{"-1", "01", "0&after=1", "1&token=x", "999999999999999999999999"} {
		if rec := run(n, "", false); rec.Code != 400 {
			t.Errorf("accepted %q", n)
		}
	}
	// The first flush revokes one contributing source. No more bytes,
	// including an error envelope, may be written on this connection.
	rec := httptest.NewRecorder()
	streamAIEvents(revokeAnswer{rec, func() { revoked = true }}, httptest.NewRequest("GET", "/events?after=0", nil), read)
	if rec.Body.String() != data[:strings.IndexByte(data, '\n')+1] || !revoked {
		t.Fatal("wrote after revocation", rec.Body.String())
	}
	if rec := run("1", cursor, false); rec.Code != 404 || strings.Contains(rec.Body.String(), job) {
		t.Fatal("resumed revoked source")
	}
}

type revokeAnswer struct {
	*httptest.ResponseRecorder
	revoke func()
}

func (w revokeAnswer) Flush() { w.ResponseRecorder.Flush(); w.revoke() }

func TestAIEventLogoutDuringRead(t *testing.T) {
	sessions := auth.NewSessionStore()
	u := &auth.User{ID: "owner", SessionID: "sid", SessionEpoch: 2, Provider: "local"}
	sessions.Store(auth.RefreshSession{Token: "token", UserID: u.ID, SessionID: u.SessionID, SessionEpoch: 2, Provider: "local", ExpiresAt: time.Now().Add(time.Hour)})
	next := guardAnswerSession(sessions, u, func(_ context.Context, n int64, _ string) (contract.AnswerEvent, bool, error) {
		if n == 1 {
			if _, err := sessions.Rotate("token"); err != nil {
				t.Fatal(err)
			}
		}
		if n >= 2 {
			return contract.AnswerEvent{}, true, nil
		}
		return contract.AnswerEvent{Sequence: n + 1, Kind: "state", Payload: &contract.AnswerPayload{State: "running"}}, false, nil
	})
	rec := httptest.NewRecorder()
	streamAIEvents(rec, httptest.NewRequest("GET", "/events?after=0", nil), next)
	if bytes.Count(rec.Body.Bytes(), []byte{'\n'}) != 1 {
		t.Fatalf("expected one frame before logout, got %q", rec.Body.String())
	}
}
