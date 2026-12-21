package helm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// Fixtures are trimmed copies of real Artifact Hub responses
// (GET /packages/search?ts_query_web=cert-manager&kind=0 and
// GET /packages/helm/cert-manager/cert-manager/1.14.0, 2026-12-20).

type fxPkg struct {
	repo, name, home, source, maintainer, logo string
	verified, official                         bool
	versions                                   []string
}

func (p fxPkg) searchItem() string {
	return fmt.Sprintf(`{"package_id":"f475c82a-27a5-4f71-8413-fe70d31268a2","name":%q,"normalized_name":%q,
"category":6,"logo_image_id":%q,"stars":998,"official":false,"cncf":true,"description":"A Helm chart",
"version":"9.9.9","app_version":"v9.9.9","license":"Apache-2.0","deprecated":false,"signed":true,"ts":1797527016,
"repository":{"url":"https://charts.example.io","kind":0,"name":%q,"official":%t,"display_name":%q,
"repository_id":"f4c99bff-136d-4481-b701-9964b6c28e6e","scanner_disabled":false,"organization_name":%q,
"verified_publisher":%t,"organization_display_name":%q}}`,
		p.name, p.name, p.logo, p.repo, p.official, p.repo+" charts", p.repo+"-org", p.verified, p.repo+" org")
}

func (p fxPkg) versionBody(version string) string {
	var avail []string
	for _, v := range p.versions {
		avail = append(avail, fmt.Sprintf(`{"version":%q,"app_version":"v%s","contains_security_updates":false,"prerelease":false,"ts":1797521781}`, v, v))
	}
	return fmt.Sprintf(`{"package_id":"f475c82a-27a5-4f71-8413-fe70d31268a2","name":%q,"normalized_name":%q,
"category":6,"official":false,"description":"A Helm chart","logo_image_id":%q,"home_url":%q,
"links":[{"url":%q,"name":"source"}],"version":%q,"available_versions":[%s],"app_version":"v%s",
"maintainers":[{"name":%q,"email":"maintainers@example.com"}],
"repository":{"repository_id":"f4c99bff-136d-4481-b701-9964b6c28e6e","name":%q,"display_name":%q,
"url":"https://charts.example.io","private":false,"kind":0,"verified_publisher":%t,"official":%t,
"scanner_disabled":false,"organization_name":%q,"organization_display_name":%q}}`,
		p.name, p.name, p.logo, p.home, p.source, version, strings.Join(avail, ","), version,
		p.maintainer, p.repo, p.repo+" charts", p.verified, p.official, p.repo+"-org", p.repo+" org")
}

// fakeAH serves search results for one chart and per-version package bodies.
type fakeAH struct {
	srv      *httptest.Server
	requests atomic.Int64
	mu       sync.Mutex
	headers  []http.Header
	paths    []string
}

func newFakeAH(t *testing.T, chart string, total int, pkgs ...fxPkg) (*fakeAH, *ArtifactHub) {
	t.Helper()
	f := &fakeAH{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		f.mu.Lock()
		f.headers = append(f.headers, r.Header.Clone())
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()
		if r.URL.Path == "/packages/search" {
			if r.URL.Query().Get("ts_query_web") != chart || r.URL.Query().Get("kind") != "0" || r.URL.Query().Get("limit") != "60" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			var items []string
			for _, p := range pkgs {
				items = append(items, p.searchItem())
			}
			if total == 0 {
				total = len(items)
			}
			w.Header().Set("Pagination-Total-Count", fmt.Sprint(total))
			fmt.Fprintf(w, `{"packages":[%s]}`, strings.Join(items, ","))
			return
		}
		for _, p := range pkgs {
			prefix := "/packages/helm/" + p.repo + "/" + p.name
			if r.URL.Path == prefix {
				fmt.Fprint(w, p.versionBody(p.versions[0]))
				return
			}
			for _, v := range p.versions {
				if r.URL.Path == prefix+"/"+v {
					fmt.Fprint(w, p.versionBody(v))
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"message":""}`)
	}))
	t.Cleanup(f.srv.Close)
	ah := NewArtifactHub(f.srv.URL)
	ah.limiter = rate.NewLimiter(rate.Inf, 1)
	return f, ah
}

func TestArtifactHub_CachesSearch(t *testing.T) {
	f, ah := newFakeAH(t, "cert-manager", 0,
		fxPkg{repo: "cert-manager", name: "cert-manager", versions: []string{"1.14.0"}},
		fxPkg{repo: "other", name: "cert-manager-csi", versions: []string{"0.1.0"}})
	for i := 0; i < 2; i++ {
		got, err := ah.Search(context.Background(), "cert-manager")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Ref != "cert-manager/cert-manager" || got[0].Repo.Org != "cert-manager-org" {
			t.Fatalf("search = %+v, want only the exact-name package", got)
		}
	}
	if n := f.requests.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

func TestArtifactHub_NoIdentityHeaders(t *testing.T) {
	f, ah := newFakeAH(t, "cert-manager", 0, fxPkg{repo: "cert-manager", name: "cert-manager", versions: []string{"1.14.0"}})
	ctx := context.Background()
	if _, err := ah.Search(ctx, "cert-manager"); err != nil {
		t.Fatal(err)
	}
	if _, err := ah.Package(ctx, "cert-manager/cert-manager"); err != nil {
		t.Fatal(err)
	}
	if _, err := ah.HasVersion(ctx, "cert-manager/cert-manager", "1.14.0"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.headers) != 3 {
		t.Fatalf("requests = %d, want 3", len(f.headers))
	}
	for _, h := range f.headers {
		if h.Get("Authorization") != "" || h.Get("Cookie") != "" {
			t.Fatalf("identity header sent: %v", h)
		}
		if ua := h.Get("User-Agent"); ua != "k8sCenter" {
			t.Fatalf("User-Agent = %q, want k8sCenter", ua)
		}
	}
}

func TestArtifactHub_PackageAndVersion(t *testing.T) {
	f, ah := newFakeAH(t, "cert-manager", 0, fxPkg{
		repo: "cert-manager", name: "cert-manager", home: "https://cert-manager.io",
		source: "https://github.com/cert-manager/cert-manager", maintainer: "cert-manager-maintainers",
		logo: "6d75ecff", verified: true, versions: []string{"1.22.0", "1.14.0"},
	})
	ctx := context.Background()
	p, err := ah.Package(ctx, "cert-manager/cert-manager")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "cert-manager" || p.Version != "1.22.0" || p.HomeURL != "https://cert-manager.io" ||
		len(p.Links) != 1 || p.Links[0] != "https://github.com/cert-manager/cert-manager" ||
		len(p.Maintainers) != 1 || p.Maintainers[0] != "cert-manager-maintainers" ||
		len(p.Versions) != 2 || !p.Repo.Verified || p.Repo.DisplayName != "cert-manager charts" ||
		p.Repo.URL != "https://charts.example.io" || p.Icon != "https://artifacthub.io/image/6d75ecff" {
		t.Fatalf("package = %+v", p)
	}
	// Artifact Hub stores semver without the "v" a chart's version may carry.
	if ok, err := ah.HasVersion(ctx, "cert-manager/cert-manager", "v1.14.0"); err != nil || !ok {
		t.Fatalf("HasVersion(v1.14.0) = %v, %v; want true", ok, err)
	}
	if ok, err := ah.HasVersion(ctx, "cert-manager/cert-manager", "1.13.0"); err != nil || ok {
		t.Fatalf("HasVersion(1.13.0) = %v, %v; want false, nil", ok, err)
	}
	if _, err := ah.Package(ctx, "no-slash"); err == nil {
		t.Fatal("Package accepted a malformed ref")
	}
	if _, err := ah.HasVersion(ctx, "a/b/c", "1.0.0"); err == nil {
		t.Fatal("HasVersion accepted a malformed ref")
	}
	_ = f
}

func statusServer(t *testing.T, code int) *ArtifactHub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }))
	t.Cleanup(srv.Close)
	ah := NewArtifactHub(srv.URL)
	ah.limiter = rate.NewLimiter(rate.Inf, 1)
	return ah
}

func TestArtifactHub_429IsUnreachable(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		ah := statusServer(t, code)
		if _, err := ah.Search(context.Background(), "x"); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("HTTP %d: err = %v, want ErrUnreachable", code, err)
		}
		if _, err := ah.HasVersion(context.Background(), "a/b", "1.0.0"); !errors.Is(err, ErrUnreachable) {
			t.Fatalf("HTTP %d HasVersion: err = %v, want ErrUnreachable", code, err)
		}
	}
	ah := statusServer(t, http.StatusBadRequest)
	if _, err := ah.Search(context.Background(), "x"); err == nil || errors.Is(err, ErrUnreachable) {
		t.Fatalf("HTTP 400: err = %v, want a plain error", err)
	}
	// A closed server is a network error.
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	if _, err := NewArtifactHub(srv.URL).Search(context.Background(), "x"); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("network error: err = %v, want ErrUnreachable", err)
	}
}

func TestArtifactHub_BodyCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"packages":[],"pad":"`+strings.Repeat("a", maxAHBody)+`"}`)
	}))
	t.Cleanup(srv.Close)
	if _, err := NewArtifactHub(srv.URL).Search(context.Background(), "x"); err == nil {
		t.Fatal("oversized body accepted")
	}
}

func TestArtifactHub_CancelledContextReturnsPromptly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(srv.Close)
	ah := NewArtifactHub(srv.URL)
	ah.limiter = rate.NewLimiter(rate.Every(time.Hour), 1)
	ah.limiter.Allow() // drain the bucket so the next call must wait on the limiter
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := ah.Search(ctx, "x")
	if err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err = %v after %v, want a prompt error", err, time.Since(start))
	}
	ah.limiter = rate.NewLimiter(rate.Inf, 1)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	start = time.Now()
	if _, err := ah.Search(ctx2, "x"); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("hung request: err = %v after %v", err, time.Since(start))
	}
}

func TestTTLCache_CapAndExpiry(t *testing.T) {
	c := newTTLCache(time.Hour, 3, 1<<20)
	for i := 0; i < 5; i++ {
		c.put(fmt.Sprint(i), ahResult{status: 200})
	}
	if n := len(c.m); n > 3 {
		t.Fatalf("cache holds %d entries, cap 3", n)
	}
	if _, ok := c.get("4"); !ok {
		t.Fatal("newest entry evicted")
	}
	c.ttl = -time.Second
	c.put("old", ahResult{status: 200})
	if _, ok := c.get("old"); ok {
		t.Fatal("expired entry served")
	}
}

// I2: the cache holds a byte budget as well as an entry cap.
func TestTTLCache_ByteBudget(t *testing.T) {
	big := func() ahResult {
		return ahResult{status: 200, pkgs: []AHPackage{{HomeURL: strings.Repeat("h", 300)}}}
	}
	if sz := big().size(); sz < 300 || sz > 1000 {
		t.Fatalf("size of a 300-byte entry = %d", sz)
	}
	c := newTTLCache(time.Hour, 100, 3*big().size())
	for i := 0; i < 10; i++ {
		c.put(fmt.Sprint(i), big())
		if c.bytes > c.budget {
			t.Fatalf("after %d puts the cache holds %d bytes, budget %d", i+1, c.bytes, c.budget)
		}
	}
	if n := len(c.m); n != 3 {
		t.Errorf("cache holds %d entries, want the 3 the budget fits", n)
	}
	if _, ok := c.get("9"); !ok {
		t.Error("newest entry evicted")
	}
	c.put("huge", ahResult{status: 200, pkgs: []AHPackage{{HomeURL: strings.Repeat("h", 4*big().size())}}})
	if _, ok := c.get("huge"); ok || c.bytes > c.budget {
		t.Errorf("an entry over the whole budget was cached (bytes %d)", c.bytes)
	}
}

// I2: a cached package is the parsed package, not the body: a large readme
// in the response does not stay in memory.
func TestArtifactHub_CachesParsedPackageNotBody(t *testing.T) {
	p := fxPkg{repo: "r", name: "app", versions: []string{"1.0.0"}}
	readme := strings.Repeat("r", 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := p.versionBody("1.0.0")
		fmt.Fprint(w, body[:len(body)-1]+`,"readme":"`+readme+`"}`)
	}))
	t.Cleanup(srv.Close)
	ah := NewArtifactHub(srv.URL)
	ah.limiter = rate.NewLimiter(rate.Inf, 1)
	got, err := ah.Package(context.Background(), "r/app")
	if err != nil || got.Ref != "r/app" || len(got.Versions) != 1 {
		t.Fatalf("package = %+v, %v", got, err)
	}
	if ah.cache.bytes > 16<<10 || len(ah.cache.m) != 1 {
		t.Errorf("cache holds %d bytes in %d entries after one package with a 1 MiB readme", ah.cache.bytes, len(ah.cache.m))
	}
}

// A server that cleans paths, redirects, or answers with another version must
// not pass the exact-version check.
func TestHasVersion_RequiresExactVersionInBody(t *testing.T) {
	latest := fxPkg{repo: "r", name: "app", versions: []string{"2.0.0", "1.0.0"}}
	var paths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/packages/helm/r/app/redirect-me":
			http.Redirect(w, r, "/packages/helm/r/app", http.StatusMovedPermanently)
		case "/packages/helm/r/app/1.0.0":
			fmt.Fprint(w, latest.versionBody("2.0.0")) // mismatched body
		default: // the latest package for anything else, like a path-cleaning router
			fmt.Fprint(w, latest.versionBody("2.0.0"))
		}
	}))
	t.Cleanup(srv.Close)
	ah := NewArtifactHub(srv.URL)
	ah.limiter = rate.NewLimiter(rate.Inf, 1)
	ctx := context.Background()
	for _, v := range []string{"..", ".", "a/b", "redirect-me", "1.0.0", "", "v", "latest"} {
		if ok, err := ah.HasVersion(ctx, "r/app", v); ok {
			t.Errorf("HasVersion(%q) = true, %v; want false", v, err)
		}
	}
	if ok, err := ah.HasVersion(ctx, "r/app", "v2.0.0"); err != nil || !ok {
		t.Fatalf("HasVersion(v2.0.0) = %v, %v; want true", ok, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		if strings.HasSuffix(p, "/..") || strings.HasSuffix(p, "/.") || strings.Count(p, "/") > 5 {
			t.Errorf("unsafe version reached the network: %q", p)
		}
	}
}
