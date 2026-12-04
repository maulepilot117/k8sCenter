package passkey

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	yubiKey5 = "cb69481e-8ff7-4039-93ec-0a2729a154a8" // in the snapshot
	googlePM = "ea9b8d66-4d01-1d21-3ce4-b6b48cb575d4" // in the snapshot
	notKnown = "11111111-2222-3333-4444-555555555555"
)

func aaguidBytes(t *testing.T, s string) []byte {
	t.Helper()
	id := uuid.MustParse(s)
	return id[:]
}

func TestSnapshotIsValid(t *testing.T) {
	raw := map[string]string{}
	if err := json.Unmarshal(snapshotJSON, &raw); err != nil {
		t.Fatalf("snapshot does not parse: %v", err)
	}
	if len(raw) < 400 {
		t.Fatalf("snapshot has %d names; want the full community list (417)", len(raw))
	}
	p := NewProviderNames()
	if len(p.snapshot) != len(raw) {
		t.Errorf("%d of %d snapshot entries survive cleaning; every entry should be a canonical AAGUID with a name", len(p.snapshot), len(raw))
	}
	if got := p.Name(aaguidBytes(t, yubiKey5)); got != "YubiKey 5 Series" {
		t.Errorf("YubiKey 5 from the snapshot = %q", got)
	}
}

// Covers R33: C-MDS first, then the snapshot, then "Unknown provider".
func TestProviderNames_LookupOrder(t *testing.T) {
	p := NewProviderNames()
	p.Replace(85, map[string]string{
		googlePM:                               "Google Password Manager (C-MDS)",
		"2fc0579f-8113-47ea-b116-bb5a8db9202a": "Live Only",
	})

	for _, tc := range []struct {
		name   string
		aaguid []byte
		want   string
	}{
		{"C-MDS wins over the snapshot", aaguidBytes(t, googlePM), "Google Password Manager (C-MDS)"},
		{"C-MDS only", aaguidBytes(t, "2fc0579f-8113-47ea-b116-bb5a8db9202a"), "Live Only"},
		{"snapshot only", aaguidBytes(t, yubiKey5), "YubiKey 5 Series"},
		{"in neither", aaguidBytes(t, notKnown), UnknownProvider},
		{"all zeros", make([]byte, 16), UnknownProvider},
		{"missing", nil, UnknownProvider},
		{"short", []byte{1, 2, 3}, UnknownProvider},
		{"long", make([]byte, 17), UnknownProvider},
	} {
		if got := p.Name(tc.aaguid); got != tc.want {
			t.Errorf("%s: Name = %q; want %q", tc.name, got, tc.want)
		}
	}
	if p.Serial() != 85 {
		t.Errorf("Serial = %d; want 85", p.Serial())
	}
}

func TestProviderNames_ReplaceNeverGoesBack(t *testing.T) {
	p := NewProviderNames()
	if p.Serial() != 0 {
		t.Fatalf("fresh Serial = %d; want 0", p.Serial())
	}
	key := aaguidBytes(t, notKnown)

	p.Replace(5, map[string]string{notKnown: "Five"})
	p.Replace(4, map[string]string{notKnown: "Four"})
	p.Replace(5, map[string]string{notKnown: "Five again"})
	if got := p.Name(key); got != "Five" || p.Serial() != 5 {
		t.Errorf("after older and equal copies = %q at %d; want Five at 5", got, p.Serial())
	}
	p.Replace(6, map[string]string{"NOT-AN-AAGUID": "x", notKnown: "  Six‮  "})
	if got := p.Name(key); got != "Six" || p.Serial() != 6 {
		t.Errorf("after a newer copy = %q at %d; want the cleaned name Six at 6", got, p.Serial())
	}
}

func TestParseConvenienceMetadata(t *testing.T) {
	// Shaped like the spec's example (§3.1.3), icons included.
	doc := `{"no": 85,
	  "` + googlePM + `": {"friendlyNames": {"en-US": "Google Password Manager"},
	     "providerLogoDark": "data:image/svg+xml;base64,PHN2Zz48L3N2Zz4=", "providerLogoLight": "data:image/svg+xml;base64,AA=="},
	  "A25342C0-3CDC-4414-8E46-F4807FCA511C": {"friendlyNames": {"en-US": "YubiKey 5 Series with NFC", "ja-Hani-JP": "x"},
	     "icon": "data:image/png;base64,iVBORw0KGgo="},
	  "00000000-0000-0000-0000-000000000000": {"friendlyNames": {"en-US": "Zero"}},
	  "2fc0579f-8113-47ea-b116-bb5a8db9202a": {"friendlyNames": {"de-DE": "Nur Deutsch"}},
	  "3fc0579f-8113-47ea-b116-bb5a8db9202a": "not an object",
	  "4fc0579f-8113-47ea-b116-bb5a8db9202a": {"friendlyNames": {"en-US": 7}},
	  "5fc0579f-8113-47ea-b116-bb5a8db9202a": {"friendlyNames": {"en-US": "   "}},
	  "{6fc0579f-8113-47ea-b116-bb5a8db9202a}": {"friendlyNames": {"en-US": "Braced"}},
	  "legalHeader": {"anything": [1, 2, {"x": null}]}
	}`
	serial, names, err := ParseConvenienceMetadata(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("ParseConvenienceMetadata: %v", err)
	}
	want := map[string]string{
		googlePM:                               "Google Password Manager",
		"a25342c0-3cdc-4414-8e46-f4807fca511c": "YubiKey 5 Series with NFC",
	}
	if serial != 85 || fmt.Sprint(names) != fmt.Sprint(want) {
		t.Errorf("got serial %d, names %v; want 85, %v", serial, names, want)
	}
	for _, v := range names {
		if strings.Contains(v, "data:") {
			t.Errorf("an icon leaked into a name: %q", v)
		}
	}
}

func TestParseConvenienceMetadata_Rejects(t *testing.T) {
	for name, doc := range map[string]string{
		"empty":           ``,
		"array":           `[]`,
		"no serial":       `{"` + googlePM + `": {"friendlyNames": {"en-US": "G"}}}`,
		"negative serial": `{"no": -1}`,
		"fraction serial": `{"no": 1.5}`,
		"huge serial":     `{"no": 99999999999999999999}`,
		"string serial":   `{"no": "abc"}`,
		"truncated":       `{"no": 1, "` + googlePM + `": {"friendlyNames": {"en-US": "G"`,
		"unclosed":        `{"no": 1`,
	} {
		if _, _, err := ParseConvenienceMetadata(strings.NewReader(doc)); err == nil {
			t.Errorf("%s: parsed without error", name)
		}
	}
}

// repeatReader yields one byte forever.
type repeatReader byte

func (r repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}
	return len(p), nil
}

func TestParseConvenienceMetadata_SizeCaps(t *testing.T) {
	// An endless string value must stop at the byte cap, not read forever.
	endless := io.MultiReader(strings.NewReader(`{"no": 1, "x": "`), repeatReader('a'))
	if _, _, err := ParseConvenienceMetadata(endless); !errors.Is(err, ErrProviderMetadataTooLarge) {
		t.Errorf("endless body = %v; want ErrProviderMetadataTooLarge", err)
	}

	var b strings.Builder
	b.WriteString(`{"no": 1`)
	for i := range maxProviderNames + 1 {
		fmt.Fprintf(&b, `, "%s": {"friendlyNames": {"en-US": "n"}}`, uuid.NewSHA1(uuid.NameSpaceOID, fmt.Append(nil, i)))
	}
	b.WriteString(`}`)
	if _, _, err := ParseConvenienceMetadata(strings.NewReader(b.String())); !errors.Is(err, ErrProviderMetadataTooLarge) {
		t.Errorf("%d names = %v; want ErrProviderMetadataTooLarge", maxProviderNames+1, err)
	}
}

func TestCleanName(t *testing.T) {
	long := strings.Repeat("é", MaxProviderNameRunes+10)
	for _, tc := range []struct{ in, want string }{
		{"YubiKey 5", "YubiKey 5"},
		{"  padded  ", "padded"},
		{"tab\tand\nnewline", "tab and newline"},
		{"many    spaces", "many spaces"},
		{"bell\x07\x00nul", "bellnul"},
		{"evil‮gnp.exe", "evilgnp.exe"},
		{"zero​width", "zerowidth"},
		{"bad\xffutf8", "bad�utf8"},
		{"  ", ""},
		{long, strings.Repeat("é", MaxProviderNameRunes)},
		{strings.Repeat("a", MaxProviderNameRunes-1) + " b", strings.Repeat("a", MaxProviderNameRunes-1)},
	} {
		got := cleanName(tc.in)
		if got != tc.want {
			t.Errorf("cleanName(%q) = %q; want %q", tc.in, got, tc.want)
		}
		if n := utf8.RuneCountInString(got); n > MaxProviderNameRunes {
			t.Errorf("cleanName(%q) has %d runes; cap is %d", tc.in, n, MaxProviderNameRunes)
		}
	}
}
