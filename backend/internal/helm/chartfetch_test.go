package helm

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/time/rate"
	"helm.sh/helm/v4/pkg/chart"
)

// chartTgz builds a minimal chart archive.
func chartTgz(t *testing.T, name, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for path, body := range map[string]string{
		name + "/Chart.yaml":        fmt.Sprintf("apiVersion: v2\nname: %s\nversion: %s\n", name, version),
		name + "/templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n",
		name + "/values.yaml":       "a: 1\n",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: path, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestRepoChartURL_RelativeAndAbsolute(t *testing.T) {
	allowLoopback(t)
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "apiVersion: v1\nentries:\n  nginx:\n  - version: 1.3.0\n    urls:\n    - charts/nginx-1.3.0.tgz\n  - version: v1.4.0\n    urls:\n    - https://cdn.example.com/nginx-1.4.0.tgz\n  - version: 1.5.0\n    urls: []\n  other:\n  - version: 9.9.9\n    urls:\n    - o.tgz\n")
	})
	ctx := context.Background()
	if got, err := RepoChartURL(ctx, u, "nginx", "1.3.0"); err != nil || got != u+"/charts/nginx-1.3.0.tgz" {
		t.Fatalf("relative: %q %v", got, err)
	}
	if got, err := RepoChartURL(ctx, u+"/", "nginx", "1.4.0"); err != nil || got != "https://cdn.example.com/nginx-1.4.0.tgz" {
		t.Fatalf("absolute: %q %v", got, err)
	}
	for _, v := range []string{"2.0.0", "1.5.0"} {
		if _, err := RepoChartURL(ctx, u, "nginx", v); !errors.Is(err, errChartNotInSource) {
			t.Fatalf("%s: %v", v, err)
		}
	}
}

func TestRepoChartURL_JSONUrlsBeforeVersion(t *testing.T) {
	allowLoopback(t)
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"entries":{"nginx":[{"urls":["a/b.tgz","c.tgz"],"version":"1.3.0"}]}}`)
	})
	if got, err := RepoChartURL(context.Background(), u, "nginx", "1.3.0"); err != nil || got != u+"/a/b.tgz" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestFetchChart_LoadsAndChecks(t *testing.T) {
	allowLoopback(t)
	tgz := chartTgz(t, "nginx", "1.3.0")
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { w.Write(tgz) })
	ctx := context.Background()
	c, digest, err := FetchChart(ctx, u+"/nginx-1.3.0.tgz", "nginx", "v1.3.0")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(tgz); digest != hex.EncodeToString(sum[:]) {
		t.Errorf("digest = %q, want the sha256 of the archive", digest)
	}
	if acc, err := chart.NewAccessor(c); err != nil || acc.Name() != "nginx" {
		t.Fatalf("%v %v", acc, err)
	}
	for _, tc := range [][2]string{{"nginx", "1.4.0"}, {"redis", "1.3.0"}} {
		if _, _, err := FetchChart(ctx, u+"/x.tgz", tc[0], tc[1]); !errors.Is(err, errChartMismatch) {
			t.Fatalf("%v: %v", tc, err)
		}
	}
}

func TestFetchChart_Bounds(t *testing.T) {
	allowLoopback(t)
	ctx := context.Background()
	big := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte{'x'}, maxChartBytes+1<<20))
	})
	if _, _, err := FetchChart(ctx, big+"/c.tgz", "nginx", "1.3.0"); !errors.Is(err, errChartTooLarge) {
		t.Fatalf("big: %v", err)
	}
	if _, _, err := FetchChart(ctx, "oci://example.com/nginx", "nginx", "1.3.0"); !errors.Is(err, ErrOCIUnsupported) {
		t.Fatalf("oci: %v", err)
	}
	if _, _, err := FetchChart(ctx, "ftp://example.com/c.tgz", "nginx", "1.3.0"); err == nil {
		t.Fatal("ftp accepted")
	}
	// A redirect to a blocked address is refused.
	redir := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/c.tgz", http.StatusFound)
	})
	if _, _, err := FetchChart(ctx, redir+"/c.tgz", "nginx", "1.3.0"); !errors.Is(err, errRedirectBlocked) {
		t.Fatalf("redirect: %v", err)
	}
	for code, want := range map[int]bool{503: true, 429: true, 404: false} {
		srv := serve(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
		_, _, err := FetchChart(ctx, srv+"/c.tgz", "nginx", "1.3.0")
		if err == nil || errors.Is(err, ErrUnreachable) != want {
			t.Fatalf("%d: %v", code, err)
		}
	}
}

func TestFetchChart_PrivateAddressRefused(t *testing.T) {
	// validateURL is the production one here: loopback is not allowed.
	_, _, err := FetchChart(context.Background(), "http://127.0.0.1:1/c.tgz", "nginx", "1.3.0")
	if !errors.Is(err, ErrRepoURLNotAllowed) {
		t.Fatalf("%v", err)
	}
}

func TestArtifactHubChartURL(t *testing.T) {
	body := `{"name":"nginx","version":"1.3.0","content_url":"https://charts.example.io/nginx-1.3.0.tgz","repository":{"name":"r"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/nginx/1.3.0") {
			fmt.Fprint(w, body)
			return
		}
		fmt.Fprint(w, strings.Replace(strings.Replace(body, "1.3.0", "1.4.0", 1), `"content_url":"https://charts.example.io/nginx-1.3.0.tgz",`, `"content_url":"",`, 1))
	}))
	t.Cleanup(srv.Close)
	ah := NewArtifactHub(srv.URL)
	ah.limiter = rate.NewLimiter(rate.Inf, 1)
	ctx := context.Background()
	if got, err := ah.ChartURL(ctx, "r/nginx", "1.3.0"); err != nil || got != "https://charts.example.io/nginx-1.3.0.tgz" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := ah.ChartURL(ctx, "r/nginx", "1.4.0"); !errors.Is(err, errChartNotInSource) {
		t.Fatalf("%v", err)
	}
}

func TestFetchChart_DecompressedOverflowIsTooLarge(t *testing.T) {
	allowLoopback(t)
	old := maxChartDecompressed
	maxChartDecompressed = 1 << 10
	t.Cleanup(func() { maxChartDecompressed = old })
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := strings.Repeat("a", 64<<10) // compresses to a few dozen bytes
	tw.WriteHeader(&tar.Header{Name: "nginx/Chart.yaml", Mode: 0o644, Size: int64(len(body))})
	tw.Write([]byte(body))
	tw.Close()
	gz.Close()
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { w.Write(buf.Bytes()) })
	if _, _, err := FetchChart(context.Background(), u+"/c.tgz", "nginx", "1.3.0"); !errors.Is(err, errChartTooLarge) {
		t.Fatalf("%v", err)
	}
}

func TestFetchChart_SourceFailuresAreUnreadable(t *testing.T) {
	allowLoopback(t)
	ctx := context.Background()
	nf := serve(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	junk := serve(t, func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("not a gzip")) })
	for name, u := range map[string]string{"404": nf + "/c.tgz", "garbage": junk + "/c.tgz", "scheme": "ftp://x/c.tgz", "unparsable": "http://[::1/c.tgz"} {
		if _, _, err := FetchChart(ctx, u, "nginx", "1.3.0"); !errors.Is(err, errChartUnreadable) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
