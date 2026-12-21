package helm

import (
	"encoding/base64"
	"strings"
	"testing"
)

// FuzzMaskSecrets: a manifest is chart output and can hold anything. Oracles:
// no panic, and no byte sequence placed as a Secret data value reaches the
// output (the value is prefixed so the check cannot match fixed text).
func FuzzMaskSecrets(f *testing.F) {
	for _, s := range []string{"", "a", "hunter2", "line\nbreak", "\x00\xff", "a: &x [*x]"} {
		f.Add([]byte(s), "kind: [unclosed")
	}
	f.Fuzz(func(t *testing.T, value []byte, other string) {
		secret := "SENTINEL" + base64.StdEncoding.EncodeToString(value)
		for _, m := range []string{
			"kind: Secret\ndata:\n  k: " + secret + "\n---\n" + other,
			"kind: List\nitems:\n- kind: Secret\n  data:\n    k: " + secret + "\n---\n" + other,
			"kind: Secret\ndata:\n  k: {n: [" + secret + "]}\n",
		} {
			if strings.Contains(maskSecrets(m), secret) {
				t.Fatalf("secret value leaked for %q in %q", value, m)
			}
		}
	})
}
