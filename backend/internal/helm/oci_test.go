package helm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeRegistry is a minimal OCI distribution server for one repository.
type fakeRegistry struct {
	tags      []string
	manifests map[string][]byte // by tag
	blobs     map[string][]byte // by digest
	basicAuth string            // when set, every request must carry it
	challenge string            // when set, requests without "Bearer tok" get this WWW-Authenticate
	blobTo    string            // when set, blob requests are redirected here
	blobHits  atomic.Int32
	mu        sync.Mutex
	authSeen  []string
}

// start serves f and returns host:port.
func (f *fakeRegistry) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.authSeen = append(f.authSeen, r.Header.Get("Authorization"))
		f.mu.Unlock()
		if f.basicAuth != "" && r.Header.Get("Authorization") != f.basicAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.challenge != "" && r.Header.Get("Authorization") != "Bearer tok" {
			w.Header().Set("WWW-Authenticate", f.challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/tags/list"):
			json.NewEncoder(w).Encode(map[string]any{"name": "charts/nginx", "tags": f.tags})
		case strings.Contains(p, "/manifests/"):
			m, ok := f.manifests[path.Base(p)]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", sha256Digest(m))
			w.Header().Set("Content-Length", strconv.Itoa(len(m)))
			if r.Method != http.MethodHead {
				w.Write(m)
			}
		case strings.Contains(p, "/blobs/"):
			f.blobHits.Add(1)
			if f.blobTo != "" {
				http.Redirect(w, r, f.blobTo+p, http.StatusTemporaryRedirect)
				return
			}
			b, ok := f.blobs[path.Base(p)]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// helmManifest is a Helm chart manifest with one chart layer.
func helmManifest(layerDigest string, layerSize int64) []byte {
	cfg := []byte("{}")
	m, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.cncf.helm.config.v1+json", "digest": sha256Digest(cfg), "size": len(cfg)},
		"layers": []map[string]any{
			{"mediaType": ociChartLayerType, "digest": layerDigest, "size": layerSize},
		},
	})
	return m
}

// chartRegistry serves nginx 1.3.0 as a real chart layer.
func chartRegistry(t *testing.T) (*fakeRegistry, []byte) {
	tgz := chartTgz(t, "nginx", "1.3.0")
	d := sha256Digest(tgz)
	return &fakeRegistry{
		tags:      []string{"1.3.0"},
		manifests: map[string][]byte{"1.3.0": helmManifest(d, int64(len(tgz)))},
		blobs:     map[string][]byte{d: tgz},
	}, tgz
}

func TestOCIVersions_ListsSemverTags(t *testing.T) {
	allowLoopback(t)
	reg := &fakeRegistry{tags: []string{"1.0.0", "1.2.0_build.1", "latest"}}
	host := reg.start(t)
	got, err := OCIVersions(context.Background(), "oci://"+host+"/charts/nginx", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"1.2.0+build.1", "1.0.0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("versions = %v, want %v", got, want)
	}
}

func TestFetchOCIChart_RefusesOversizedLayerBeforeDownload(t *testing.T) {
	allowLoopback(t)
	reg := &fakeRegistry{manifests: map[string][]byte{"1.3.0": helmManifest(sha256Digest([]byte("x")), maxChartBytes+1)}}
	host := reg.start(t)
	_, _, err := FetchOCIChart(context.Background(), "oci://"+host+"/charts/nginx", "nginx", "1.3.0", nil)
	if !errors.Is(err, errChartTooLarge) {
		t.Fatalf("err = %v, want errChartTooLarge", err)
	}
	if n := reg.blobHits.Load(); n != 0 {
		t.Fatalf("blob endpoint hit %d times", n)
	}
}

func TestFetchOCIChart_DigestMismatchRefused(t *testing.T) {
	allowLoopback(t)
	reg, tgz := chartRegistry(t)
	tampered := append([]byte(nil), tgz...)
	tampered[len(tampered)-1] ^= 0xff
	reg.blobs[sha256Digest(tgz)] = tampered
	host := reg.start(t)
	_, _, err := FetchOCIChart(context.Background(), "oci://"+host+"/charts/nginx", "nginx", "1.3.0", nil)
	if !errors.Is(err, errChartUnreadable) {
		t.Fatalf("err = %v, want errChartUnreadable", err)
	}
}

func TestFetchOCIChart_LoadsAndPinsDigest(t *testing.T) {
	allowLoopback(t)
	reg, tgz := chartRegistry(t)
	host := reg.start(t)
	ctx := context.Background()
	c, digest, err := FetchOCIChart(ctx, "oci://"+host+"/charts/nginx", "nginx", "1.3.0", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c == nil || "sha256:"+digest != sha256Digest(tgz) {
		t.Fatalf("digest = %q, want the sha256 of the layer", digest)
	}
	if _, _, err := FetchOCIChart(ctx, "oci://"+host+"/charts/nginx", "nginx", "9.9.9", nil); !errors.Is(err, errChartNotInSource) {
		t.Fatalf("missing tag: %v", err)
	}
	if _, _, err := FetchOCIChart(ctx, "oci://"+host+"/charts/nginx", "redis", "1.3.0", nil); !errors.Is(err, errChartMismatch) {
		t.Fatalf("wrong name: %v", err)
	}
	// FetchChart dispatches oci:// and ignores a tag on the reference.
	if _, d, err := FetchChart(ctx, "oci://"+host+"/charts/nginx:0.0.1", "nginx", "1.3.0", nil); err != nil || d != digest {
		t.Fatalf("FetchChart oci: %q %v", d, err)
	}
}

func TestFetchOCIChart_OversizedManifestRefused(t *testing.T) {
	allowLoopback(t)
	big := []byte(fmt.Sprintf(`{"schemaVersion":2,"layers":[],"pad":%q}`, strings.Repeat("x", maxOCIManifestBytes)))
	reg := &fakeRegistry{manifests: map[string][]byte{"1.3.0": big}}
	host := reg.start(t)
	_, _, err := FetchOCIChart(context.Background(), "oci://"+host+"/charts/nginx", "nginx", "1.3.0", nil)
	if !errors.Is(err, errChartUnreadable) {
		t.Fatalf("err = %v, want errChartUnreadable", err)
	}
}

func TestOCI_CredentialsNeverSentToPlainHTTPRealm(t *testing.T) {
	allowLoopback(t)
	var realmLog authLog
	realm := serve(t, func(w http.ResponseWriter, r *http.Request) {
		realmLog.add(r)
		fmt.Fprint(w, `{"token":"tok"}`)
	})
	reg, _ := chartRegistry(t)
	reg.challenge = `Bearer realm="` + realm + `/token",service="test"`
	host := reg.start(t)
	// Plain http stands in for https only for the registry itself.
	plainHTTPAuthOK = func(u *url.URL) bool { return u.Host == host }
	creds := &RepoCredentials{"u", "p"}
	ctx := context.Background()
	if _, err := OCIVersions(ctx, "oci://"+host+"/charts/nginx", creds); !errors.Is(err, errPlainHTTPAuth) {
		t.Fatalf("versions: err = %v, want errChartUnreadable", err)
	}
	if _, _, err := FetchOCIChart(ctx, "oci://"+host+"/charts/nginx", "nginx", "1.3.0", creds); !errors.Is(err, errChartUnreadable) {
		t.Fatalf("chart: err = %v, want errChartUnreadable", err)
	}
	for _, h := range realmLog.all() {
		if h != "" {
			t.Fatalf("http realm received Authorization %q", h)
		}
	}
}

func TestFetchChart_CredentialsNeverOverPlainHTTP(t *testing.T) {
	allowLoopback(t)
	plainHTTPAuthOK = func(*url.URL) bool { return false }
	var log authLog
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { log.add(r) })
	creds := &RepoCredentials{"u", "p"}
	if _, err := RepoVersions(context.Background(), u, "nginx", creds); !errors.Is(err, errChartUnreadable) {
		t.Fatalf("index: %v", err)
	}
	if _, _, err := FetchChart(context.Background(), u+"/c.tgz", "nginx", "1.3.0", creds); !errors.Is(err, errChartUnreadable) {
		t.Fatalf("chart: %v", err)
	}
	if n := len(log.all()); n != 0 {
		t.Fatalf("server saw %d requests", n)
	}
}

func TestOCIVersions_MissingRepositoryIsNotInSource(t *testing.T) {
	allowLoopback(t)
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known"}]}`)
	})
	if _, err := OCIVersions(context.Background(), "oci://"+strings.TrimPrefix(srv, "http://")+"/charts/nginx", nil); !errors.Is(err, errChartNotInSource) {
		t.Fatalf("err = %v, want errChartNotInSource", err)
	}
}

func TestFetchOCIChart_BlobRedirectDropsCredentials(t *testing.T) {
	allowLoopback(t)
	reg, tgz := chartRegistry(t)
	var cdnLog authLog
	cdn := serve(t, func(w http.ResponseWriter, r *http.Request) { cdnLog.add(r); w.Write(tgz) })
	reg.basicAuth = basic("u", "p")
	reg.blobTo = cdn
	host := reg.start(t)
	if _, _, err := FetchOCIChart(context.Background(), "oci://"+host+"/charts/nginx", "nginx", "1.3.0", &RepoCredentials{"u", "p"}); err != nil {
		t.Fatal(err)
	}
	if got := cdnLog.all(); len(got) != 1 || got[0] != "" {
		t.Fatalf("redirect target saw Authorization %q", got)
	}
}
