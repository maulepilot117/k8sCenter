package helm

import "testing"

// FuzzResourceRefs: the release manifest is read from a Secret anyone with
// write access to the namespace could have planted. Oracles: no panic, and
// every reported object has a kind.
func FuzzResourceRefs(f *testing.F) {
	for _, seed := range []string{twoObjectManifest, "kind: [unclosed", "", "---\n---", "a: &x [*x]"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, manifest string) {
		refs, err := resourceRefs(manifest)
		if err != nil {
			return
		}
		for i, r := range refs {
			if r.Kind == "" {
				t.Fatalf("ref %d has no kind: %+v", i, r)
			}
		}
	})
}
