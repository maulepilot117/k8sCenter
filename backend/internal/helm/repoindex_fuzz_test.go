package helm

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	sigsyaml "sigs.k8s.io/yaml"
)

// refYAMLVersions is the reference decoder for the differential oracle.
func refYAMLVersions(body []byte, chart string) ([]string, bool) {
	var idx struct {
		Entries map[string][]struct {
			Version string `yaml:"version"`
		} `yaml:"entries"`
	}
	if yaml.Unmarshal(body, &idx) != nil {
		return nil, false
	}
	var out []string
	for _, e := range idx.Entries[chart] {
		out = append(out, e.Version)
	}
	return out, true
}

// FuzzParseIndex: index bodies come from user-typed URLs. Oracles: no panic;
// every returned version is non-empty; for small bodies yaml.v3 also decodes,
// the versions returned are a subsequence of yaml.v3's for that chart. Hermetic.
func FuzzParseIndex(f *testing.F) {
	f.Add([]byte(sampleIndex), "web")
	f.Add([]byte(strings.ReplaceAll(sampleIndex, "\n", "\r\n")), "web")
	f.Add([]byte(`{"entries":{"web":[{"version":"1.0.0"}]}}`), "web")
	f.Add([]byte("entries:\n  web:\n  - description: |\n      version: 9.9.9\n    version: 1.0.0\n"), "web")
	f.Add([]byte("entries:\n  \"web\":\n  - version: \"1.0.0\"\n  - version: 'x' # c\n"), "web")
	f.Add([]byte("entries:\n  web:\n  - version: ~\n  - version: null\n"), "web")
	f.Add([]byte("x:\r\n-\r\n-\r\n"), "web")
	f.Add([]byte("x:\n? ab\n? cd\n"), "web")
	f.Add([]byte("x:\n- - - a\n"), "web")
	f.Add([]byte("entries:\n  web:\n  - description: \"foo\n    version: 9.9.9\n    bar\"\n    version: 1.0.0\n"), "web")
	f.Add([]byte("entries:\n  web:\n  - description: 'foo\n    version: 9.9.9\n    bar'\n    version: 1.0.0\n"), "web")
	f.Add([]byte("entries:\n  other:\n  - description: \"foo\n  web:\n  - version: 9.9.9\n  x\"\n    version: 1.0.0\n"), "web")
	f.Add([]byte("generated: \"a\nentries:\n  web:\n  - version: 9.9.9\n  \"\n"), "web")
	f.Add([]byte(`{"entries":{"web":[{"version":"1.0.0"}`), "web")
	f.Add([]byte("entries: [1,2]"), "web")
	f.Add([]byte("&a [*a]"), "")
	for _, b := range spoofBodies {
		f.Add([]byte(b), "web")
	}
	if y, err := sigsyaml.Marshal(helmGeneratedIndex()); err == nil {
		f.Add(y, "web")
	}
	f.Fuzz(func(t *testing.T, body []byte, chart string) {
		got, err := parseIndex(strings.NewReader(string(body)), chart)
		for _, v := range got {
			if v == "" {
				t.Fatal("empty version returned")
			}
		}
		if err != nil || len(body) > 64<<10 {
			return
		}
		// The result must be a subsequence of yaml.v3's: missing versions are
		// allowed, extra, reordered, duplicated or altered ones are not.
		if ref, ok := refYAMLVersions(body, chart); ok {
			rest := nonEmpty(ref)
			for _, v := range got {
				i := slices.Index(rest, v)
				if i < 0 {
					t.Fatalf("got %q, not a subsequence of yaml.v3 result %q", got, ref)
				}
				rest = rest[i+1:]
			}
		}
	})
}

// FuzzRepoChartURL: the chart URL comes out of an attacker-controlled index.
// Oracles: no panic; the URL is "" or text of the body (a JSON escape may
// decode to text the body does not hold verbatim). Hermetic.
func FuzzRepoChartURL(f *testing.F) {
	f.Add([]byte("entries:\n  web:\n  - version: 1.2.0\n    urls:\n    - charts/web-1.2.0.tgz\n"), "web", "1.2.0")
	f.Add([]byte("entries:\n  web:\n  - urls:\n    - \"a.tgz\"\n    version: v1.2.0\n"), "web", "1.2.0")
	f.Add([]byte(`{"entries":{"web":[{"urls":["a/b.tgz"],"version":"1.2.0"}]}}`), "web", "1.2.0")
	f.Add([]byte(`{"entries":{"web":[{"urls":[1,{"x":[]},"b.tgz"],"version":"1.2.0"}]}}`), "web", "1.2.0")
	f.Add([]byte("entries:\n  web:\n  - version: 1.2.0\n    urls: []\n"), "web", "1.2.0")
	f.Fuzz(func(t *testing.T, body []byte, chart, version string) {
		got, _ := parseChartURL(strings.NewReader(string(body)), chart, version)
		if got != "" && !strings.Contains(string(body), got) && !strings.Contains(string(body), `\`) {
			t.Fatalf("url %q is not in the body", got)
		}
	})
}
