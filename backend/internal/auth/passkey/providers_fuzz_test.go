package passkey

// providers_fuzz_test.go — FuzzParseConvenienceMetadata (passkey plan U9b).
// The C-MDS body crosses the network unsigned, so the parser is a seam for
// attacker-influenced bytes (a hostile mirror, a compromised CDN).
//
// Oracles (docs/solutions/backend-resilience-conventions.md):
//   - A: the parser never panics on any body.
//   - B: every name it returns is safe display text — non-empty, valid
//     UTF-8, at most MaxProviderNameRunes, no control or format character,
//     no edge or doubled space — keyed by a canonical non-zero AAGUID, and
//     never more than maxProviderNames of them.
//   - Resolver: installing the parsed copy and looking up arbitrary 16 bytes
//     never panics and always yields a non-empty name.

import (
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func FuzzParseConvenienceMetadata(f *testing.F) {
	for _, seed := range []string{
		`{"no": 85, "ea9b8d66-4d01-1d21-3ce4-b6b48cb575d4": {"friendlyNames": {"en-US": "Google Password Manager"}, "providerLogoDark": "data:image/svg+xml;base64,AA=="}}`,
		`{"no": 1, "A25342C0-3CDC-4414-8E46-F4807FCA511C": {"friendlyNames": {"en-US": "  YubiKey‮\u0007  5  "}}}`,
		`{"no": 2, "00000000-0000-0000-0000-000000000000": {"friendlyNames": {"en-US": "Zero"}}}`,
		`{"no": 3, "2fc0579f-8113-47ea-b116-bb5a8db9202a": {"friendlyNames": {"en-US": 7}}, "x": [1, {"y": null}]}`,
		`{"no": 4, "2fc0579f-8113-47ea-b116-bb5a8db9202a": "str", "3fc0579f-8113-47ea-b116-bb5a8db9202a": {"friendlyNames": {"en-US": "` + strings.Repeat("é", 200) + `"}}}`,
		`{"no": -1}`,
		`{"no": 1e3}`,
		`{"no": 1`,
		`[]`,
		``,
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > 1<<16 {
			return // the byte cap has its own test; keep runs fast
		}
		serial, names, err := ParseConvenienceMetadata(strings.NewReader(string(body)))
		if err != nil {
			if names != nil || serial != 0 {
				t.Fatalf("error %v came with serial %d and %d names", err, serial, len(names))
			}
			return
		}
		if serial < 0 {
			t.Fatalf("negative serial %d", serial)
		}
		if len(names) > maxProviderNames {
			t.Fatalf("%d names; cap is %d", len(names), maxProviderNames)
		}
		for key, name := range names {
			if canon, ok := canonicalAAGUID(key); !ok || canon != key {
				t.Fatalf("key %q is not a canonical non-zero AAGUID", key)
			}
			assertDisplaySafe(t, name)
		}

		p := NewProviderNames()
		p.Replace(serial+1, names)
		probe := make([]byte, 16)
		copy(probe, body)
		if got := p.Name(probe); got == "" {
			t.Fatal("Name returned an empty string")
		}
	})
}

func assertDisplaySafe(t *testing.T, name string) {
	t.Helper()
	if name == "" || !utf8.ValidString(name) {
		t.Fatalf("name %q is empty or not UTF-8", name)
	}
	if n := utf8.RuneCountInString(name); n > MaxProviderNameRunes {
		t.Fatalf("name has %d runes; cap is %d", n, MaxProviderNameRunes)
	}
	if strings.TrimSpace(name) != name || strings.Contains(name, "  ") {
		t.Fatalf("name %q has edge or doubled spaces", name)
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || (unicode.IsSpace(r) && r != ' ') {
			t.Fatalf("name %q carries %U", name, r)
		}
	}
}
