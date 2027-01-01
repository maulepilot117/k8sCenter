package resources

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestPodQueryEquivalence(t *testing.T) {
	h, _, _ := remoteEventsHandler(t, podFixtures(), podFixtures()...)
	for _, cluster := range []string{"local", remoteTestClusterID} {
		for _, paging := range []string{"", "&paging=native-v1"} {
			run := func(query string) *httptest.ResponseRecorder {
				req := resourceRequest(cluster, "pods", nil)
				req.URL.RawQuery = query + paging
				w := httptest.NewRecorder()
				h.HandleListResource(w, req)
				return w
			}
			const canonical = "limit=10&phase=Running&phase=Failed&table=pod-v1&labelSelector=tier%21%3Dcanary"
			want := run(canonical)
			got := run(canonical + "&phase=%zz&limit=1&table=bad&labelSelector=bad&continue=&continue=bad")
			if want.Code != 200 || got.Code != want.Code || got.Body.String() != want.Body.String() {
				t.Fatalf("%s %s: %d %s vs %d %s", cluster, paging, got.Code, got.Body, want.Code, want.Body)
			}
			if run(canonical+"&phase=invalid").Code != 400 || run("labelSelector=%3D%3D").Code != 400 {
				t.Fatalf("%s %s: invalid filter accepted", cluster, paging)
			}
		}
	}
}

func TestLogTailMatchesScanner(t *testing.T) {
	for _, n := range []int{0, 1, 8191, 8192, 8193, 65536, 1<<20 - 2, 1<<20 - 1, 1 << 20, 1<<20 + 1} {
		for _, suffix := range []string{"", "\r", "\n", "\r\nnext\n"} {
			body := "first\r\n\n" + strings.Repeat("x", n) + suffix
			scanner := bufio.NewScanner(strings.NewReader(body))
			scanner.Buffer(make([]byte, 64<<10), 1<<20)
			var want []string
			for scanner.Scan() {
				want = append(want, scanner.Text())
			}
			got, truncated := readLogTail(t.Context(), strings.NewReader(body))
			if !slices.Equal(got, want) || truncated != (scanner.Err() != nil) {
				t.Fatalf("size %d suffix %q: got %d lines (cut=%v), want %d (err=%v)", n, suffix, len(got), truncated, len(want), scanner.Err())
			}
		}
	}
}

func TestLogTailReadErrorAndCancellation(t *testing.T) {
	r := io.MultiReader(strings.NewReader("complete\npartial\r"), iotest.ErrReader(errors.New("stream interrupted")))
	if got, cut := readLogTail(t.Context(), r); !cut || !slices.Equal(got, []string{"complete", "partial"}) {
		t.Fatalf("stream failure: %q cut=%v", got, cut)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, cut := readLogTail(ctx, strings.NewReader("private\n")); !cut || got != nil {
		t.Fatal("canceled tail returned content")
	}
}

func BenchmarkLogTailLineSize(b *testing.B) {
	for _, size := range []int{8 << 10, 64 << 10, 512 << 10, 1 << 20} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			body := strings.Repeat("x", size) + "\n"
			b.ReportAllocs()
			for b.Loop() {
				_, cut := readLogTail(b.Context(), strings.NewReader(body))
				if cut != (size >= 1<<20) {
					b.Fatal("limit")
				}
			}
		})
	}
}

func TestLogTailTerminalReadAtLimit(t *testing.T) {
	// net/http can return the last bytes and io.EOF together. In that case
	// Scanner gets a final token before it has to grow its buffer.
	body := strings.Repeat("x", 1<<20)
	scanner := bufio.NewScanner(iotest.DataErrReader(strings.NewReader(body)))
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	if !scanner.Scan() || scanner.Text() != body || scanner.Scan() || scanner.Err() != nil {
		t.Fatal("invalid reference fixture")
	}
	got, cut := readLogTail(t.Context(), iotest.DataErrReader(strings.NewReader(body)))
	if cut || len(got) != 1 || got[0] != body {
		t.Fatalf("lost terminal line: %d lines, cut=%v", len(got), cut)
	}
}

func TestLogTailCanceledBeforeRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stream := strings.NewReader("first\n")
	initial := stream.Len()
	lines, cut := readLogTail(ctx, stream)
	if lines != nil || !cut || stream.Len() != initial {
		t.Fatal("canceled request started a new read")
	}
}

func TestPodQueryAccessBeforeFiltering(t *testing.T) {
	h, _, remote := remoteEventsHandler(t, podFixtures(), podFixtures()...)
	h.AccessChecker = NewAlwaysDenyAccessChecker()
	for _, cluster := range []string{"local", remoteTestClusterID} {
		for _, kind := range []string{"pods", "events"} {
			req := resourceRequest(cluster, kind, nil, "default")
			req.URL.RawQuery = "paging=native-v1&phase=invalid&labelSelector=%3D%3D&table=pod-v1"
			w := httptest.NewRecorder()
			h.HandleListResource(w, req)
			if w.Code != 403 || len(remote.Actions()) != 0 {
				t.Fatalf("%s %s: expected denial before filtering or listing, got %d", cluster, kind, w.Code)
			}
		}
	}
}
