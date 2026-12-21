package helm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
)

type fakeRepos map[int64]struct {
	r Repository
	c RepoCredentials
}

func (f fakeRepos) Get(_ context.Context, id int64) (*Repository, *RepoCredentials, error) {
	e, ok := f[id]
	if !ok {
		return nil, nil, ErrRepoNotFound
	}
	return &e.r, &e.c, nil
}

func basic(u, p string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u+":"+p))
}

func TestResolve_RepositoryGone(t *testing.T) {
	ctx := context.Background()
	for name, repos := range map[string]repoGetter{"unknown id": fakeRepos{}, "no store": nil} {
		if _, err := resolveSource(ctx, repos, nil, SourceRepository, "42"); !errors.Is(err, errRepoGone) {
			t.Errorf("%s: err = %v, want errRepoGone", name, err)
		}
	}
	h := &Handler{}
	h.SetRepoStore(nil) // a nil store is "no repositories", not a typed nil
	if _, err := h.resolve(ctx, SourceRepository, "42"); !errors.Is(err, errRepoGone) {
		t.Fatalf("handler: err = %v, want errRepoGone", err)
	}
}

func TestResolve_ArtifactHubOCIContentURL(t *testing.T) {
	allowLoopback(t)
	reg, tgz := chartRegistry(t)
	host := reg.start(t)
	ah := &stubAH{chartURL: "oci://" + host + "/charts/nginx:1.3.0"}
	src, err := resolveSource(context.Background(), nil, ah, SourceArtifactHub, "r/nginx")
	if err != nil {
		t.Fatal(err)
	}
	c, digest, err := src.chart(context.Background(), "nginx", "1.3.0")
	if err != nil || c == nil {
		t.Fatalf("chart: %v", err)
	}
	if "sha256:"+digest != sha256Digest(tgz) {
		t.Fatalf("digest = %q", digest)
	}
	if reg.blobHits.Load() != 1 {
		t.Fatalf("layer not fetched from the registry")
	}
}

func TestResolve_RepositoryOCIUsesCredentials(t *testing.T) {
	allowLoopback(t)
	reg, _ := chartRegistry(t)
	reg.basicAuth = basic("u", "p")
	host := reg.start(t)
	repos := fakeRepos{7: {Repository{ID: 7, Kind: RepoOCI, URL: "oci://" + host + "/charts"}, RepoCredentials{"u", "p"}}}
	ctx := context.Background()
	src, err := resolveSource(ctx, repos, nil, SourceRepository, "7")
	if err != nil {
		t.Fatal(err)
	}
	if v, err := src.versions(ctx, "nginx"); err != nil || len(v) != 1 || v[0] != "1.3.0" {
		t.Fatalf("versions: %v %v", v, err)
	}
	if _, _, err := src.chart(ctx, "nginx", "1.3.0"); err != nil {
		t.Fatalf("chart: %v", err)
	}
	// An oci link never gets credentials, so the same registry refuses it.
	src, _ = resolveSource(ctx, repos, nil, SourceOCI, "oci://"+host+"/charts/nginx")
	if _, err := src.versions(ctx, "nginx"); err == nil {
		t.Fatal("oci link was sent credentials")
	}
}

// authLog records the Authorization header of every request a server sees.
type authLog struct {
	mu   sync.Mutex
	seen []string
}

func (a *authLog) add(r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, r.Header.Get("Authorization"))
}

func (a *authLog) all() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.seen...)
}

func TestFetchChart_CredentialsOnlyToRepoHost(t *testing.T) {
	allowLoopback(t)
	tgz := chartTgz(t, "nginx", "1.3.0")
	var aLog, bLog authLog
	b := serve(t, func(w http.ResponseWriter, r *http.Request) { bLog.add(r); w.Write(tgz) })
	a := serve(t, func(w http.ResponseWriter, r *http.Request) {
		aLog.add(r)
		if r.Header.Get("Authorization") != basic("u", "p") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, "entries:\n  nginx:\n  - version: 1.3.0\n    urls:\n    - %s/nginx-1.3.0.tgz\n", b)
	})
	repos := fakeRepos{1: {Repository{ID: 1, Kind: RepoHTTP, URL: a}, RepoCredentials{"u", "p"}}}
	ctx := context.Background()
	src, err := resolveSource(ctx, repos, nil, SourceRepository, "1")
	if err != nil {
		t.Fatal(err)
	}
	if v, err := src.versions(ctx, "nginx"); err != nil || len(v) != 1 {
		t.Fatalf("versions: %v %v", v, err)
	}
	if _, _, err := src.chart(ctx, "nginx", "1.3.0"); err != nil {
		t.Fatalf("chart: %v", err)
	}
	for _, h := range aLog.all() {
		if h != basic("u", "p") {
			t.Fatalf("repository saw %q", h)
		}
	}
	if got := bLog.all(); len(got) != 1 || got[0] != "" {
		t.Fatalf("chart host saw Authorization %q", got)
	}
}

func TestFetchChart_RedirectToOtherHostDropsCredentials(t *testing.T) {
	allowLoopback(t)
	tgz := chartTgz(t, "nginx", "1.3.0")
	var aLog, bLog authLog
	b := serve(t, func(w http.ResponseWriter, r *http.Request) { bLog.add(r); w.Write(tgz) })
	a := serve(t, func(w http.ResponseWriter, r *http.Request) {
		aLog.add(r)
		if r.URL.Path == "/index.yaml" {
			fmt.Fprint(w, "entries:\n  nginx:\n  - version: 1.3.0\n    urls:\n    - nginx-1.3.0.tgz\n")
			return
		}
		http.Redirect(w, r, b+"/nginx-1.3.0.tgz", http.StatusFound)
	})
	repos := fakeRepos{1: {Repository{ID: 1, Kind: RepoHTTP, URL: a}, RepoCredentials{"u", "p"}}}
	ctx := context.Background()
	src, err := resolveSource(ctx, repos, nil, SourceRepository, "1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := src.chart(ctx, "nginx", "1.3.0"); err != nil {
		t.Fatalf("chart: %v", err)
	}
	if got := aLog.all(); len(got) != 2 || got[1] != basic("u", "p") {
		t.Fatalf("repository host saw %q, want credentials on the same-origin chart URL", got)
	}
	if got := bLog.all(); len(got) != 1 || got[0] != "" {
		t.Fatalf("redirect target saw Authorization %q", got)
	}
}
