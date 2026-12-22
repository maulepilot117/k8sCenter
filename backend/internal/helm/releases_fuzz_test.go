package helm

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// FuzzResourceRefs: the release manifest is read from a Secret anyone with
// write access to the namespace could have planted. Oracles: no panic, and
// every reported object has a kind.
func FuzzResourceRefs(f *testing.F) {
	for _, seed := range []string{twoObjectManifest, "kind: [unclosed", "", "---\n---", "a: &x [*x]"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, manifest string) {
		refs, err := resourceRefs(context.Background(), manifest)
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

// FuzzDecodeRelease: a release Secret's payload is attacker-plantable.
// Oracles: no panic, and a decoded release always has Info.
func FuzzDecodeRelease(f *testing.F) {
	f.Add([]byte("H4sIAAAAAAAA/w=="))
	f.Add([]byte("e30="))             // {}
	f.Add([]byte(`eyJpbmZvIjp7fX0=`)) // {"info":{}}
	f.Add([]byte("!!!"))
	f.Fuzz(func(t *testing.T, payload []byte) {
		s := &corev1.Secret{Data: map[string][]byte{"release": payload}}
		rel, err := decodeRelease(context.Background(), s)
		if err == nil && rel.Info == nil {
			t.Fatal("decoded release without info")
		}
	})
}
