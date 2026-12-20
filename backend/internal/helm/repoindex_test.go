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
	"testing"
)

// allowLoopback lets a loopback httptest server through the injected validator
// and dialer, and still rejects private literals so redirects can be tested.
func allowLoopback(t *testing.T) {
	t.Helper()
	ov, od := validateURL, dialContext
	validateURL = func(ctx context.Context, raw string) error {
		if strings.Contains(raw, "169.254.") {
			return errors.New("blocked")
		}
		return nil
	}
	dialContext = (&net.Dialer{}).DialContext
	t.Cleanup(func() { validateURL, dialContext = ov, od })
}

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
	if _, err := RepoVersions(context.Background(), u, "web"); err == nil {
		t.Fatal("redirect to private address succeeded")
	}
}

func TestRepoVersions_TooManyRedirects(t *testing.T) {
	allowLoopback(t)
	var u string
	u = serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, u+"/index.yaml", http.StatusFound) })
	if _, err := RepoVersions(context.Background(), u, "web"); err == nil {
		t.Fatal("redirect loop succeeded")
	}
}

func TestValidateRepoURL_RejectsPrivateAndUserinfo(t *testing.T) {
	for _, raw := range []string{"http://169.254.169.254/", "https://u:p@x.io/", "file:///", "https://x.io/?a=1", "https://x.io/#f"} {
		if err := ValidateRepoURL(context.Background(), raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}

// A cap-sized index of many entries must not blow up the 256 MiB backend.
func TestParseIndex_MemoryBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nentries:\n")
	for i := 0; b.Len() < maxIndexBytes-1024; i++ {
		fmt.Fprintf(&b, "  chart%d:\n  - version: 1.0.%d\n    description: some chart description text\n    urls: [https://example.com/c%d.tgz]\n", i, i, i)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, err := parseIndex([]byte(b.String()), "chart1"); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	mib := (after.TotalAlloc - before.TotalAlloc) >> 20
	t.Logf("index %d bytes, allocated %d MiB", b.Len(), mib)
	if mib > 128 {
		t.Fatalf("allocated %d MiB", mib)
	}
}
