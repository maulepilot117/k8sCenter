package yaml

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// FuzzParseMultiDoc verifies that ParseMultiDoc never panics on arbitrary
// input bytes. A returned error is acceptable; a panic is not.
func FuzzParseMultiDoc(f *testing.F) {
	// Seed corpus -------------------------------------------------------

	// Valid single-document
	f.Add([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n"))

	// Valid multi-document
	f.Add([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: b\n"))

	// Empty body
	f.Add([]byte{})

	// YAML anchor/alias
	f.Add([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  a: &anchor 1\n  b: *anchor\n"))

	// JSON stream, then JSON followed by YAML
	f.Add([]byte("{\"apiVersion\":\"v1\"}{}"))
	f.Add([]byte("{}\na: &a [1]\nb: *a\n"))

	// Deeply nested mapping (10 levels)
	f.Add([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: deep\ndata:\n  a:\n    b:\n      c:\n        d:\n          e:\n            f:\n              g:\n                h:\n                  i:\n                    j: leaf\n"))

	// Bare document separator only
	f.Add([]byte("---\n"))

	// Binary / non-UTF-8 bytes
	f.Add([]byte{0x00, 0x01, 0x02, 0x03, 0xff, 0xfe, 0xfd})

	// Very long scalar value (bounded to avoid artificial OOM in seeds)
	longVal := make([]byte, 0, 256)
	longVal = append(longVal, []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\ndata:\n  key: ")...)
	for range 128 {
		longVal = append(longVal, 'A')
	}
	longVal = append(longVal, '\n')
	f.Add(longVal)

	// Fuzz target -------------------------------------------------------
	f.Fuzz(func(t *testing.T, data []byte) {
		// Oracle: must never panic. Error returns are fine.
		_, _ = ParseMultiDoc(data)
	})
}

// FuzzYAMLItems verifies that the item count never falls well below what the
// parser builds, since a document that escapes it can exhaust memory.
func FuzzYAMLItems(f *testing.F) {
	for _, s := range []string{
		"[a,a,a,a,a,a,a,a]", "{a,a,a,a,a,a,a,a}", "['a':1,'a':1,'a':1,'a':1]", "k:\n-\u0085-\u0085-\u0085-\u0085-\u0085-\u0085",
		"[']',a,a,a,a,a,a,a,a]", "[\"]\",a,a,a,a,a,a,a,a]", "[a # ]\n,a,a,a,a,a,a,a,a]", "[!] a,a,a,a,a,a,a,a,a]", "['''],a,a,a,a,a,a,a']",
		"a: '['\nb: ['],',a,a,a,a,a,a,a,a]",
		"[\"\\\"]\",a,a,a,a,a,a,a,a]", "[a\", \"]\",a,a,a,a,a,a,a,a]", "[?]\n,a,a,a,a,a,a,a,a]", "{a: \"[\", b: [a,a,a,a,a,a,a,a]}", "\"[\": [a,a,a,a,a,a,a,a]",
		utf16Text(binary.LittleEndian, "[\u5d40,a,a,a,a,a,a,a,a]"), utf16Text(binary.BigEndian, "[\u405d,a,a,a,a,a,a,a,a]\n"),
		"[{a: [b,c,d,e,f,g,h]}]",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, doc []byte) {
		if bytes.IndexByte(doc, '*') >= 0 {
			return // aliases repeat nodes the parser built once
		}
		built, ok := builtNodes(doc)
		if got := yamlItems(doc); ok && built > 2*got+3 {
			t.Fatalf("builds %d nodes but counts %d items", built, got)
		}
	})
}
