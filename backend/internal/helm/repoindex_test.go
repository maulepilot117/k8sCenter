package helm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// allowLoopback lets a loopback httptest server through the injected validator
// and dialer, and still rejects private literals so redirects can be tested.
func allowLoopback(t *testing.T) {
	t.Helper()
	ov, od := validateURL, dialContext
	validateURL = func(ctx context.Context, raw string) error {
		if strings.Contains(raw, "169.254.") {
			return errBlockedTest
		}
		return nil
	}
	// Never leaves the host: only loopback can be dialled.
	dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if !strings.HasPrefix(addr, "127.0.0.1:") {
			return nil, fmt.Errorf("test dialer refuses %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	t.Cleanup(func() { validateURL, dialContext = ov, od })
}

var errBlockedTest = errors.New("blocked by validator")

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

const sampleIndex = "apiVersion: v1\nentries:\n  web:\n  - version: 1.2.0\n  - version: v1.3.0\n  - version: \"\"\n  other:\n  - version: 9.9.9\n"

func TestRepoVersions_ReadsIndex(t *testing.T) {
	allowLoopback(t)
	var ua string
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		ua = r.Header.Get("User-Agent")
		if r.URL.Path != "/index.yaml" || r.Header.Get("Authorization") != "" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, sampleIndex)
	})
	got, err := RepoVersions(context.Background(), u+"/", "web")
	if err != nil || !slices.Equal(got, []string{"1.2.0", "v1.3.0"}) || ua != "k8sCenter" {
		t.Fatalf("got %v %v ua=%q", got, err, ua)
	}
}

func TestRepoVersions_TooLarge(t *testing.T) {
	allowLoopback(t)
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("#", maxIndexBytes+10)))
	})
	if _, err := RepoVersions(context.Background(), u, "web"); !errors.Is(err, errIndexTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestRepoVersions_Statuses(t *testing.T) {
	allowLoopback(t)
	for code, unreachable := range map[int]bool{404: false, 500: true, 429: true} {
		u := serve(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
		_, err := RepoVersions(context.Background(), u, "web")
		if err == nil || errors.Is(err, ErrUnreachable) != unreachable || !strings.Contains(err.Error(), fmt.Sprint(code)) {
			t.Fatalf("%d: %v", code, err)
		}
	}
}

func TestRepoVersions_RedirectToPrivateFails(t *testing.T) {
	allowLoopback(t)
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/index.yaml", http.StatusFound)
	})
	_, err := RepoVersions(context.Background(), u, "web")
	if !errors.Is(err, errRedirectBlocked) || !errors.Is(err, errBlockedTest) || errors.Is(err, ErrUnreachable) {
		t.Fatalf("got %v", err)
	}
}

func TestRepoVersions_TooManyRedirects(t *testing.T) {
	allowLoopback(t)
	var hits atomic.Int32
	var u string
	u = serve(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, u+"/index.yaml", http.StatusFound)
	})
	_, err := RepoVersions(context.Background(), u, "web")
	if !errors.Is(err, errRedirectBlocked) || errors.Is(err, ErrUnreachable) || hits.Load() != 4 {
		t.Fatalf("hits=%d err=%v", hits.Load(), err)
	}
}

func TestRepoVersions_CancelIsNotUnreachable(t *testing.T) {
	allowLoopback(t)
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := RepoVersions(ctx, u, "web")
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnreachable) {
		t.Fatalf("got %v", err)
	}
}

// Only one index tree may be in memory at a time; a waiter honours ctx.
func TestRepoVersions_DecodeSlotHonoursContext(t *testing.T) {
	allowLoopback(t)
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, sampleIndex) })
	indexSlot <- struct{}{}
	defer func() { <-indexSlot }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := RepoVersions(ctx, u, "web"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestValidateRepoURL_RejectsPrivateAndUserinfo(t *testing.T) {
	for _, raw := range []string{"http://169.254.169.254/", "https://u:p@x.io/", "file:///", "https://x.io/?a=1", "https://x.io/#f"} {
		if err := ValidateRepoURL(context.Background(), raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}

func benignIndex() string {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nentries:\n")
	for i := 0; b.Len() < maxIndexBytes-1024; i++ {
		fmt.Fprintf(&b, "  chart%d:\n  - version: 1.0.%d\n    description: some chart description text\n    created: 2024-01-01T00:00:00Z\n    urls: [https://example.com/c%d.tgz]\n", i, i, i)
	}
	return b.String()
}

func capBody(prefix, item, sep, suffix string) string {
	return prefix + strings.Repeat(item+sep, (maxIndexBytes-len(prefix))/(len(item)+len(sep))-1) + item + suffix
}

// peakHeap runs f while sampling HeapInuse, and returns the peak growth in MiB.
func peakHeap(f func()) uint64 {
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.Load() {
				peak.Store(m.HeapInuse)
			}
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	f()
	close(stop)
	<-done
	if peak.Load() < base.HeapInuse {
		return 0
	}
	return (peak.Load() - base.HeapInuse) >> 20
}

// A cap-sized body must not blow up the 256 MiB backend: either it parses
// within the heap bound or it is rejected before parsing.
func TestParseIndex_MemoryBounded(t *testing.T) {
	bodies := map[string]string{
		"flow":  capBody("x: [", "a", ",", "]"),
		"block": capBody("x:\n", "- a", "\n", ""),
		"alias": capBody("a: &a [x]\nb: [", "*a", ",", "]"),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			var err error
			peak := peakHeap(func() { _, err = parseIndex([]byte(body), "web") })
			t.Logf("%s: %d bytes, peak +%d MiB, err=%v", name, len(body), peak, err)
			if err != nil && !errors.Is(err, errIndexTooComplex) {
				t.Fatalf("unexpected error: %v", err)
			}
			if peak > 96 {
				t.Fatalf("peak %d MiB", peak)
			}
		})
	}
	// Just under the node budget: parses, and must still fit the heap bound.
	for name, body := range map[string]string{
		"flow-at-budget":  "x: [" + strings.Repeat("a,", maxIndexNodes-10) + "a]",
		"block-at-budget": "x:\n" + strings.Repeat("- a\n", maxIndexNodes-10),
		"alias-at-budget": "a: &a [x]\nb: [" + strings.Repeat("*a,", maxIndexNodes/2-10) + "*a]",
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			peak := peakHeap(func() { _, err = parseIndex([]byte(body), "web") })
			t.Logf("%s: %d bytes, nodes %d, peak +%d MiB", name, len(body), indexNodeCount([]byte(body)), peak)
			if err != nil || peak > 96 {
				t.Fatalf("err=%v peak=%d MiB", err, peak)
			}
		})
	}
	t.Run("benign", func(t *testing.T) {
		body := benignIndex()
		var err error
		peak := peakHeap(func() { _, err = parseIndex([]byte(body), "chart1") })
		t.Logf("benign: %d bytes, nodes %d, flow nodes %d, peak +%d MiB", len(body), indexNodeCount([]byte(body)), indexNodeCount([]byte(bodies["flow"])), peak)
		if err != nil || peak > 96 {
			t.Fatalf("err=%v peak=%d MiB", err, peak)
		}
	})
}
