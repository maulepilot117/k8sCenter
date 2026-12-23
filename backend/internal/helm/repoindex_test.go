package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	sigsyaml "sigs.k8s.io/yaml"
)

// allowLoopback lets a loopback httptest server through the injected validator
// and dialer, and still rejects private literals so redirects can be tested.
func allowLoopback(t *testing.T) {
	t.Helper()
	ov, od, op, oa := validateURL, dialContext, ociPlainHTTP, plainHTTPAuthOK
	ociPlainHTTP = true
	plainHTTPAuthOK = func(*url.URL) bool { return true }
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
	t.Cleanup(func() { validateURL, dialContext, ociPlainHTTP, plainHTTPAuthOK = ov, od, op, oa })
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
	got, err := RepoVersions(context.Background(), u+"/", "web", nil)
	if err != nil || !slices.Equal(got, []string{"1.2.0", "v1.3.0"}) || ua != "k8sCenter" {
		t.Fatalf("got %v %v ua=%q", got, err, ua)
	}
}

func TestRepoVersions_TooLarge(t *testing.T) {
	allowLoopback(t)
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("#", maxIndexBytes+10)))
	})
	if _, err := RepoVersions(context.Background(), u, "web", nil); !errors.Is(err, errIndexTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestRepoVersions_Statuses(t *testing.T) {
	allowLoopback(t)
	for code, unreachable := range map[int]bool{404: false, 500: true, 429: true} {
		u := serve(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) })
		_, err := RepoVersions(context.Background(), u, "web", nil)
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
	_, err := RepoVersions(context.Background(), u, "web", nil)
	if !errors.Is(err, errRedirectBlocked) || !errors.Is(err, errBlockedTest) || errors.Is(err, ErrUnreachable) {
		t.Fatalf("got %v", err)
	}
}

// A lookup that fails says nothing about the address: it is an outage, not a
// refusal, on every path that checks one.
func TestDNSFailureIsUnreachable(t *testing.T) {
	allowLoopback(t)
	down := func(context.Context, string) error {
		return fmt.Errorf("DNS resolution failed for x: %w", &net.DNSError{Err: "server misbehaving", Name: "x", IsTemporary: true})
	}
	ctx := context.Background()
	check := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, ErrUnreachable) || errors.Is(err, ErrRepoURLNotAllowed) || errors.Is(err, errRedirectBlocked) {
			t.Errorf("%s: %v", what, err)
		}
	}
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://x/index.yaml", http.StatusFound)
	})
	validateURL = func(ctx context.Context, raw string) error {
		if strings.HasPrefix(raw, "https://x") {
			return down(ctx, raw)
		}
		return nil
	}
	_, err := RepoVersions(ctx, u, "web", nil)
	check("redirect", err)
	_, err = RepoVersions(ctx, "https://x", "web", nil)
	check("index", err)
	_, _, err = FetchChart(ctx, "https://x/c.tgz", "web", "1.0.0", nil)
	check("chart", err)
	_, err = OCIVersions(ctx, "oci://x/web", nil)
	check("oci", err)
	check("oci reference", validateOCIRef(ctx, "oci://x/web"))
}

func TestRepoVersions_TooManyRedirects(t *testing.T) {
	allowLoopback(t)
	var hits atomic.Int32
	var u string
	u = serve(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, u+"/index.yaml", http.StatusFound)
	})
	_, err := RepoVersions(context.Background(), u, "web", nil)
	if !errors.Is(err, errRedirectBlocked) || errors.Is(err, ErrUnreachable) || hits.Load() != 4 {
		t.Fatalf("hits=%d err=%v", hits.Load(), err)
	}
}

func TestRepoVersions_CancelIsNotUnreachable(t *testing.T) {
	allowLoopback(t)
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := RepoVersions(ctx, u, "web", nil)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnreachable) {
		t.Fatalf("got %v", err)
	}
}

// A client timeout (hung repo) is an outage, unlike the caller's own cancel.
func TestRepoVersions_ClientTimeoutIsUnreachable(t *testing.T) {
	allowLoopback(t)
	old := indexTimeout
	indexTimeout = 100 * time.Millisecond
	t.Cleanup(func() { indexTimeout = old })
	u := serve(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	if _, err := RepoVersions(context.Background(), u, "web", nil); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("got %v", err)
	}
}

// A repo that sends headers and part of a body, then stalls, is an outage.
func TestRepoVersions_StalledBodyIsUnreachable(t *testing.T) {
	allowLoopback(t)
	old := indexTimeout
	indexTimeout = 200 * time.Millisecond
	t.Cleanup(func() { indexTimeout = old })
	for name, part := range map[string]string{
		"yaml": "entries:\n  web:\n  - version: 1.0.0\n",
		// Stalls before the first non-whitespace byte, so the parser sees no document yet.
		"whitespace": "  \n",
		"json":       `{"entries":{"web":[{"version":"1.0.0"},`,
	} {
		t.Run(name, func(t *testing.T) {
			u := serve(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, part)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})
			_, err := RepoVersions(context.Background(), u, "web", nil)
			if !errors.Is(err, ErrUnreachable) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestValidateRepoURL_RejectsPrivateAndUserinfo(t *testing.T) {
	for _, raw := range []string{"http://169.254.169.254/", "https://u:p@x.io/", "file:///", "https://x.io/?a=1", "https://x.io/#f"} {
		if err := ValidateRepoURL(context.Background(), raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
}

// A stored repo URL is quoted in alerts that Slack renders as mrkdwn, so a
// URL whose path holds markup characters is refused; percent-encoded is fine.
func TestValidateRepoURL_RefusesUnencodedMarkup(t *testing.T) {
	for _, raw := range []string{
		"https://93.184.216.34/<!channel>",
		"https://93.184.216.34/<https://phish.example|Approve upgrade>",
		"https://93.184.216.34/a b",
	} {
		if err := ValidateRepoURL(context.Background(), raw); err == nil {
			t.Errorf("%q accepted", raw)
		}
	}
	for _, raw := range []string{"https://93.184.216.34/charts", "https://93.184.216.34/a%20b/", "http://93.184.216.34"} {
		if err := ValidateRepoURL(context.Background(), raw); err != nil {
			t.Errorf("%q refused: %v", raw, err)
		}
	}
}

func benignIndex(size int) string {
	var b strings.Builder
	b.WriteString("apiVersion: v1\nentries:\n")
	for i := 0; b.Len() < size; i++ {
		fmt.Fprintf(&b, "  chart%d:\n  - apiVersion: v2\n    version: 1.0.%d\n    description: some chart description text\n    created: 2024-01-01T00:00:00Z\n    urls:\n    - https://example.com/c%d.tgz\n", i, i, i)
	}
	return b.String()
}

func repeatTo(prefix, item string, size int) string {
	return prefix + strings.Repeat(item, (size-len(prefix))/len(item))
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

const mib4 = 4 << 20

// Memory is bounded by construction: no body shape, at any size up to the
// cap, may cost more than a small constant of heap.
func TestParseIndex_MemoryBounded(t *testing.T) {
	pre := "entries:\n  web:\n  - version: 1.0.0\n"
	bodies := map[string]string{
		"flow":         repeatTo("x: [", "a,", mib4) + "a]",
		"block":        repeatTo("x:\n", "- a\n", mib4),
		"alias":        repeatTo("a: &a [x]\nb: [", "*a,", mib4) + "*a]",
		"crlf-empty":   repeatTo("x:\r\n", "-\r\n", mib4),
		"explicit-key": repeatTo("x:\n", "? 0123456789abcdef\n", mib4),
		"nested-seq":   repeatTo("x:\n", strings.Repeat("- ", 60)+"a\n", mib4),
		"under-chart":  repeatTo(pre, "  - - - - a\n", mib4),
		"json-deep":    "{" + strings.Repeat("[", mib4),
		"json-array":   repeatTo(`{"entries":{"web":[`, `{"version":"1"},`, mib4) + `{"version":"2"}]}}`,
		"json-string":  `{"entries":{"web":[{"version":"` + strings.Repeat("a", mib4) + `"}]}}`,
		"long-line":    "entries:\n  web:\n  - version: " + strings.Repeat("a", mib4),
		"benign-64MiB": benignIndex(maxIndexBytes - 1024),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			var err error
			peak := peakHeap(func() { _, err = parseIndex(strings.NewReader(body), "chart1") })
			t.Logf("%s: %d bytes, peak +%d MiB, err=%v", name, len(body), peak, err)
			if peak > 16 {
				t.Fatalf("peak %d MiB", peak)
			}
			if name == "benign-64MiB" && err != nil {
				t.Fatal(err)
			}
		})
	}
}

var errAnyParse = errors.New("any parse error")

func TestParseIndex_Extracts(t *testing.T) {
	cases := []struct {
		name, body string
		want       []string
		err        error
	}{
		{"helm layout", sampleIndex, []string{"1.2.0", "v1.3.0"}, nil},
		{"crlf", strings.ReplaceAll(sampleIndex, "\n", "\r\n"), []string{"1.2.0", "v1.3.0"}, nil},
		{"deeper items", "entries:\n  web:\n    - version: 1.0.0\n      name: web\n    - name: web\n      version: 2.0.0\n", []string{"1.0.0", "2.0.0"}, nil},
		{"quoted key and values", "entries:\n  \"web\":\n  - version: \"1.0.0\"\n  - version: '2.0.0' # c\n  - version: 3.0.0 # c\n", []string{"1.0.0", "2.0.0", "3.0.0"}, nil},
		{"block scalar cannot spoof", "entries:\n  web:\n  - description: |\n      version: 9.9.9\n    version: 1.0.0\n", []string{"1.0.0"}, nil},
		{"nested field ignored", "entries:\n  web:\n  - maintainers:\n    - version: 9.9.9\n    version: 1.0.0\n", []string{"1.0.0"}, nil},
		{"stops at next chart", "entries:\n  web:\n  - version: 1.0.0\n  zed:\n  - version: 2.0.0\n", []string{"1.0.0"}, nil},
		{"top-level after entries", "entries:\n  web:\n  - version: 1.0.0\ngenerated: x\n  - version: 5.0.0\n", []string{"1.0.0"}, nil},
		{"chart missing", sampleIndex, nil, nil},
		{"no entries", "apiVersion: v1\n", nil, nil},
		{"flow items unsupported", "entries:\n  web: [{version: 1.0.0}]\n", nil, errIndexUnsupported},
		{"json", `{"apiVersion":"v1","entries":{"other":[{"version":"9"}],"web":[{"name":"w","version":"1.0.0","x":{"version":"7"}},{"version":"2.0.0"}]}}`, []string{"1.0.0", "2.0.0"}, nil},
		{"multi-line dq", "entries:\n  web:\n  - description: \"foo\n    version: 9.9.9\n    bar\"\n    version: 1.0.0\n", nil, errIndexUnsupported},
		{"multi-line sq", "entries:\n  web:\n  - description: 'foo\n    version: 9.9.9\n    bar'\n    version: 1.0.0\n", nil, errIndexUnsupported},
		{"multi-line hides chart", "entries:\n  other:\n  - description: \"foo\n  web:\n  - version: 9.9.9\n  x\"\n    version: 1.0.0\n", nil, errIndexUnsupported},
		{"multi-line hides chart sq", "entries:\n  other:\n  - description: 'foo\n  web:\n  - version: 9.9.9\n  x'\n    version: 1.0.0\n", nil, errIndexUnsupported},
		{"multi-line before entries", "generated: \"a\nentries:\n  web:\n  - version: 9.9.9\n  \"\n", nil, errIndexUnsupported},
		{"multi-line after dash", "entries:\n  web:\n  - \"a\n    version: 9.9.9\"\n", nil, nil},
		{"escaped quotes close", "entries:\n  web:\n  - description: \"a \\\" b\"\n    note: 'it''s'\n    version: 1.0.0\n", []string{"1.0.0"}, nil},
		{"quote in block scalar ok", "entries:\n  web:\n  - description: |\n      \"open\n    version: 1.0.0\n", []string{"1.0.0"}, nil},
		{"json cut mid-token", `{"entries":{"web":[{"version":"1.0.0"}`, nil, errAnyParse},
		{"json cut between tokens", `{"entries":{"web":[{"version":"1.0.0"},`, nil, errAnyParse},
		{"json no entries", `{"a":1}`, nil, nil},
		{"json leading whitespace", " \r\n\t{\"entries\":{\"web\":[{\"version\":\"1.0.0\"}]}}", []string{"1.0.0"}, nil},
		{"whitespace only", " \n\t\r\n", nil, nil},
		{"leading blank lines", "\n\nentries:\n  web:\n  - version: 1.0.0\n", []string{"1.0.0"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			chart := "web"
			if c.name == "chart missing" {
				chart = "nope"
			}
			got, err := parseIndex(strings.NewReader(c.body), chart)
			if !(errors.Is(err, c.err) || (c.err == errAnyParse && err != nil)) || !slices.Equal(got, c.want) {
				t.Fatalf("got %v %v", got, err)
			}
		})
	}
}

// spoofBodies try to make the extractor report a version that is not a real
// version field of a "web" entry. Each must be refused, or match yaml.v3
// (no versions when yaml.v3 cannot decode it).
var spoofBodies = []string{
	// quoted scalars spanning lines
	"entries:\n  web:\n  - description: \"foo\n    version: 9.9.9\n    bar\"\n    version: 1.0.0\n",
	"entries:\n  web:\n  - description: 'foo\n    version: 9.9.9\n    bar'\n    version: 1.0.0\n",
	"entries:\n  other:\n  - description: \"foo\n  web:\n  - version: 9.9.9\n  x\"\n    version: 1.0.0\n",
	"generated: \"a\nentries:\n  web:\n  - version: 9.9.9\n  \"\n",
	"entries:\n  web:\n  - \"a\n    version: 9.9.9\"\n",
	// a block scalar earlier in the item must not exempt later siblings
	"entries:\n  web:\n  - description: |\n      x\n    note: \"foo\n    version: 9.9.9\n    bar\"\n    version: 1.0.0\n",
	"entries:\n  other:\n  - description: |\n      x\n    note: \"foo\n  web:\n  - version: 9.9.9\n  x\"\n    version: 1.0.0\n",
	// quote openers hidden behind an anchor, a tag or a tab
	"entries:\n  web:\n  - note: &a \"foo\n    version: 9.9.9\n    bar\"\n    version: 1.0.0\n",
	"entries:\n  web:\n  - note: !!str \"foo\n    version: 9.9.9\n    bar\"\n    version: 1.0.0\n",
	"entries:\n  web:\n  - note:\t\"foo\n    version: 9.9.9\n    bar\"\n    version: 1.0.0\n",
	// flow collections spanning lines
	"entries:\n  web:\n  - annotations: {a: b,\n    version: 9.9.9\n    }\n    version: 1.0.0\n",
	"entries:\n  web:\n  - urls: [\n    version: 9.9.9\n    ]\n    version: 1.0.0\n",
	"entries:\n  web:\n  - annotations: {a: b,\n    version: 9.9.9}\n",
	// a plain version continued on the next line is longer than its first line
	"entries:\n  web:\n  - version: 1.0.0\n      junk\n",
	// Unicode line breaks split lines for YAML but not for a line scanner
	"entries:\n  web:\n  - version: 1.0.0\u2028junk\n",
	"entries:\n  web:\n  - description: |\n      x\u2028  other:\u2028  - a: b\n    version: 1.0.0\n",
	// leading whitespace is part of the first line's indent
	"  entries:\n  web:\n  - version: 9.9.9\n",
	" entries:\n web:\n - version: 9.9.9\n",
	"\n  entries:\n  web:\n  - version: 9.9.9\n",
	" 0: \nentries:\n web:\n - version: 0", // found by FuzzParseIndex: root indented past column 0
	// duplicates are ambiguous
	"entries:\n  web:\n  - version: 9.9.9\n    version: 1.0.0\n",
	"entries:\n  web:\n  - version: 9.9.9\n  web:\n  - version: 1.0.0\n",
	`{"entries":{"web":[{"version":"9.9.9","version":"1.0.0"}]}}`,
	`{"entries":{"web":[{"version":"9.9.9"}],"web":[{"version":"1.0.0"}]}}`,
}

func nonEmpty(vs []string) []string {
	return slices.DeleteFunc(slices.Clone(vs), func(v string) bool { return v == "" })
}

func TestParseIndex_Spoofs(t *testing.T) {
	for i, body := range spoofBodies {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			got, err := parseIndex(strings.NewReader(body), "web")
			if errors.Is(err, errIndexUnsupported) {
				return
			}
			ref, _ := refYAMLVersions([]byte(body), "web")
			if err != nil || !slices.Equal(got, nonEmpty(ref)) {
				t.Fatalf("got %q %v, yaml.v3 %q", got, err, ref)
			}
		})
	}
}

// helmIndexEntry and helmIndex mirror repo.ChartVersion and repo.IndexFile
// (helm.sh/helm/v4/pkg/repo/v1), whose WriteFile is sigs.k8s.io/yaml.Marshal
// and WriteJSONFile json.MarshalIndent. Importing the repo package itself
// would pull ORAS, kustomize and wazero into go.mod.
type helmIndexEntry struct {
	*chartv2.Metadata
	URLs    []string  `json:"urls"`
	Created time.Time `json:"created"`
	Digest  string    `json:"digest,omitempty"`
}

type helmIndex struct {
	APIVersion  string                       `json:"apiVersion"`
	Generated   time.Time                    `json:"generated"`
	Entries     map[string][]*helmIndexEntry `json:"entries"`
	Annotations map[string]string            `json:"annotations,omitempty"`
}

func helmGeneratedIndex() helmIndex {
	long := strings.Repeat("word ", 40)
	at := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	full := &helmIndexEntry{Metadata: &chartv2.Metadata{
		Name: "web", Version: "1.0.0", APIVersion: "v2", AppVersion: "1.10",
		// folds as a multi-line double-quoted scalar with escapes
		Description: long + "\ttab \"q\" 'sq' version: 9.9.9 #z" + long,
		// a literal block holding YAML-looking text
		Home:     "line1\nline2: \"x\"\n  version: 9.9.9\n- version: 9.9.9\n",
		Icon:     "line1\n\tline2",
		Keywords: []string{"a: b", "#c", "- d", "'e", "\"f", "", "true", "123", long, "x'" + long + "'y", "\"" + long},
		Annotations: map[string]string{
			"artifacthub.io/changes": "- kind: added\n  description: version: 9.9.9\n",
			"x.io/long":              long + "é" + long, "y": "{a: b}", "z": "[1]", "123": "&a", "w": "*b", "v": "|x",
			"u": " lead", "t": "trail ", "r": "null", "q": "~", "p": long + "\\" + long, "o": "a\n\nb\n",
		},
		Maintainers:  []*chartv2.Maintainer{{Name: "n", Email: "e@x"}, {Name: "version: 9.9.9"}},
		Dependencies: []*chartv2.Dependency{{Name: "d", Version: ">=1.0.0 <2", Repository: "https://x", Tags: []string{}}},
	}, URLs: []string{"https://example.com/web-1.0.0.tgz"}, Created: at, Digest: "abc"}
	return helmIndex{
		APIVersion: "v1", Generated: at, Annotations: map[string]string{"k": long},
		Entries: map[string][]*helmIndexEntry{
			"web": {
				full,
				{Metadata: &chartv2.Metadata{Name: "web", Version: "1.2.0-rc.1+b", APIVersion: "v2"}, URLs: []string{}},
				{Metadata: &chartv2.Metadata{Name: "web", Version: "1.10", Description: long + long}},
				{Metadata: &chartv2.Metadata{Name: "web", Version: "1e3"}},
			},
			"123":   {{Metadata: &chartv2.Metadata{Name: "123", Version: "0.1"}}},
			"other": {{Metadata: &chartv2.Metadata{Name: "other", Version: "9.9.9", Description: long}}},
		},
	}
}

// The grammar the extractor accepts must cover what Helm writes.
func TestParseIndex_HelmGenerated(t *testing.T) {
	idx := helmGeneratedIndex()
	y, err := sigsyaml.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	j, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string][]byte{"yaml": y, "json": j} {
		for _, chart := range []string{"web", "123", "other", "missing"} {
			got, err := parseIndex(strings.NewReader(string(body)), chart)
			ref, ok := refYAMLVersions(body, chart)
			if err != nil || !ok || !slices.Equal(got, nonEmpty(ref)) {
				t.Fatalf("%s/%s: got %q %v, yaml.v3 %q (decodes=%v)\n%s", name, chart, got, err, ref, ok, body)
			}
		}
	}
	if got, _ := parseIndex(strings.NewReader(string(y)), "web"); !slices.Equal(got, []string{"1.0.0", "1.2.0-rc.1+b", "1.10", "1e3"}) {
		t.Fatalf("web: %q", got)
	}
}
