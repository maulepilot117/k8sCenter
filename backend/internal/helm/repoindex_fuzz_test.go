package helm

import (
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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
// every version returned is one yaml.v3 saw for that chart. Hermetic.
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
		if ref, ok := refYAMLVersions(body, chart); ok {
			for _, v := range got {
				if !slices.Contains(ref, v) {
					t.Fatalf("version %q not in yaml.v3 result %q", v, ref)
				}
			}
		}
	})
}
