package helm

import "testing"

// FuzzParseIndex: index bodies come from user-typed URLs. Oracles: no panic;
// every returned version is non-empty. Hermetic: no network.
func FuzzParseIndex(f *testing.F) {
	f.Add([]byte(sampleIndex), "web")
	f.Add([]byte("entries: {web: [{version: 1}]}"), "web")
	f.Add([]byte("entries: {web: nope}"), "web")
	f.Add([]byte("entries: [1,2]"), "web")
	f.Add([]byte("&a [*a]"), "")
	f.Fuzz(func(t *testing.T, body []byte, chart string) {
		got, err := parseIndex(body, chart)
		if err != nil {
			return
		}
		for _, v := range got {
			if v == "" {
				t.Fatal("empty version returned")
			}
		}
	})
}
