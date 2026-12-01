package passkey

// providers.go — passkey provider names (passkey plan U9b, KTD15, R33).
//
// A passkey's AAGUID names the authenticator model or the password manager
// that holds it. Names resolve at display time, in this order:
//
//  1. the cached FIDO Convenience Metadata Service (C-MDS) copy, which
//     provider_refresh.go keeps current through the store;
//  2. aaguid_snapshot.json, built into the binary: the names from the
//     community passkeydeveloper/passkey-authenticator-aaguids
//     combined_aaguid.json at commit cd4f847a (2026-11-15). That list is
//     deprecated in favour of C-MDS, stopped taking submissions on
//     2026-11-01 and carries no licence; only AAGUID -> name pairs are kept,
//     and its maintainers advise keeping such a final copy as a fallback;
//  3. UnknownProvider.
//
// A missing or all-zero AAGUID skips the lookup. The name is display only:
// under "none" attestation the AAGUID is self-reported, so nothing may decide
// access from it. C-MDS also carries icons as SVG data: URLs; they are never
// kept, so they can never be rendered.

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

// UnknownProvider is shown when no source names a passkey's AAGUID (R33).
const UnknownProvider = "Unknown provider"

const (
	// MaxProviderNameRunes caps a provider name. C-MDS asks publishers to
	// stay under 63 characters; the cap leaves room for longer community
	// names while bounding what a hostile copy can make the UI render.
	MaxProviderNameRunes = 128
	// MaxProviderMetadataBytes caps a C-MDS response. The real copy is
	// about 5.4 MB, almost all of it icons.
	MaxProviderMetadataBytes = 32 << 20
	// maxProviderNames caps how many names one copy may carry (the real
	// copy has a few hundred), which bounds the cached row.
	maxProviderNames = 20000
	// enUS is the language tag C-MDS makes mandatory in friendlyNames.
	enUS = "en-US"
)

// ErrProviderMetadataTooLarge is returned for a response over
// MaxProviderMetadataBytes or with more than maxProviderNames names.
var ErrProviderMetadataTooLarge = errors.New("provider metadata is too large")

//go:embed aaguid_snapshot.json
var snapshotJSON []byte

// ProviderNames resolves AAGUIDs to provider names. It is safe for
// concurrent use; the C-MDS copy is swapped atomically.
type ProviderNames struct {
	snapshot map[string]string
	live     atomic.Pointer[providerCopy]
}

type providerCopy struct {
	serial int64
	names  map[string]string
}

// builtinSnapshot parses aaguid_snapshot.json once; resolvers share the
// result read-only. The snapshot is built into the binary, so one that does
// not parse is a build defect and panics; TestSnapshotIsValid guards it.
var builtinSnapshot = sync.OnceValue(func() map[string]string {
	raw := map[string]string{}
	if err := json.Unmarshal(snapshotJSON, &raw); err != nil {
		panic(fmt.Sprintf("passkey: built-in AAGUID snapshot does not parse: %v", err))
	}
	return cleanNames(raw)
})

// NewProviderNames returns a resolver holding the built-in snapshot and no
// C-MDS copy yet.
func NewProviderNames() *ProviderNames {
	return &ProviderNames{snapshot: builtinSnapshot()}
}

// Name returns the provider name for a 16-byte AAGUID, or UnknownProvider.
func (p *ProviderNames) Name(aaguid []byte) string {
	key, ok := aaguidKey(aaguid)
	if !ok {
		return UnknownProvider
	}
	if c := p.live.Load(); c != nil {
		if name, found := c.names[key]; found {
			return name
		}
	}
	if name, found := p.snapshot[key]; found {
		return name
	}
	return UnknownProvider
}

// Serial is the C-MDS serial of the copy in use, 0 when there is none.
func (p *ProviderNames) Serial() int64 {
	if c := p.live.Load(); c != nil {
		return c.serial
	}
	return 0
}

// Replace installs a C-MDS copy read from the store. A copy whose serial is
// not above the current one is ignored, so a slow reader cannot roll the
// names back. Names are cleaned again: the store is trusted, but this keeps
// the display rules in one place.
func (p *ProviderNames) Replace(serial int64, names map[string]string) {
	next := &providerCopy{serial: serial, names: cleanNames(names)}
	for {
		cur := p.live.Load()
		if cur != nil && cur.serial >= serial {
			return
		}
		if p.live.CompareAndSwap(cur, next) {
			return
		}
	}
}

// ParseConvenienceMetadata reads a C-MDS response (FIDO Convenience Metadata
// Service v1.0, §3.1.3): one JSON object whose "no" member is the serial and
// whose other members are AAGUIDs mapped to ConvenienceDetails. It keeps the
// serial and each AAGUID's friendlyNames["en-US"], cleaned. Members that are
// not a canonical lower-case AAGUID, the all-zero AAGUID, entries that are
// not objects, and empty names are skipped; a missing or invalid serial, a
// malformed document or one over the size caps is an error. It reads at most
// MaxProviderMetadataBytes+1 bytes from r.
func ParseConvenienceMetadata(r io.Reader) (serial int64, names map[string]string, err error) {
	dec := json.NewDecoder(&capReader{r: r, left: MaxProviderMetadataBytes})
	dec.UseNumber()

	if err := expectDelim(dec, '{'); err != nil {
		return 0, nil, err
	}
	names = map[string]string{}
	haveSerial := false
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return 0, nil, parseError(err)
		}
		key, _ := tok.(string) // object keys are always strings

		if key == "no" {
			var n json.Number
			if err := dec.Decode(&n); err != nil {
				return 0, nil, parseError(err)
			}
			v, err := n.Int64()
			if err != nil || v < 0 {
				return 0, nil, fmt.Errorf("provider metadata serial %q is not a non-negative integer", n.String())
			}
			serial, haveSerial = v, true
			continue
		}

		aaguid, isAAGUID := canonicalAAGUID(key)
		if !isAAGUID {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return 0, nil, parseError(err)
			}
			continue
		}
		var details struct {
			FriendlyNames map[string]string `json:"friendlyNames"`
		}
		if err := dec.Decode(&details); err != nil {
			// A wrongly typed entry is skipped; the decoder has already
			// consumed the whole value. Anything else is a broken document.
			if _, typeErr := errors.AsType[*json.UnmarshalTypeError](err); typeErr {
				continue
			}
			return 0, nil, parseError(err)
		}
		name := cleanName(details.FriendlyNames[enUS])
		if name == "" {
			continue
		}
		names[aaguid] = name
		if len(names) > maxProviderNames {
			return 0, nil, ErrProviderMetadataTooLarge
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return 0, nil, err
	}
	if !haveSerial {
		return 0, nil, errors.New(`provider metadata has no serial ("no")`)
	}
	return serial, names, nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return parseError(err)
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("provider metadata: want %q, got %v", want, tok)
	}
	return nil
}

func parseError(err error) error {
	if errors.Is(err, ErrProviderMetadataTooLarge) {
		return ErrProviderMetadataTooLarge
	}
	return fmt.Errorf("parsing provider metadata: %w", err)
}

// capReader fails once more than left bytes have been read, so an
// oversized body is an error rather than a silently truncated document.
type capReader struct {
	r    io.Reader
	left int64
}

func (c *capReader) Read(p []byte) (int, error) {
	if c.left < 0 {
		return 0, ErrProviderMetadataTooLarge
	}
	if int64(len(p)) > c.left+1 {
		p = p[:c.left+1]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	if c.left < 0 {
		return n, ErrProviderMetadataTooLarge
	}
	return n, err
}

// aaguidKey formats a 16-byte AAGUID as its canonical key; a missing, short
// or all-zero AAGUID has none.
func aaguidKey(aaguid []byte) (string, bool) {
	if len(aaguid) != 16 {
		return "", false
	}
	id, err := uuid.FromBytes(aaguid)
	if err != nil || id == uuid.Nil {
		return "", false
	}
	return id.String(), true
}

// canonicalAAGUID accepts only the lower-case hyphenated form C-MDS uses
// (an upper-case key is lowered), and never the all-zero AAGUID.
func canonicalAAGUID(key string) (string, bool) {
	if len(key) != 36 {
		return "", false
	}
	key = strings.ToLower(key)
	id, err := uuid.Parse(key)
	if err != nil || id == uuid.Nil || id.String() != key {
		return "", false
	}
	return key, true
}

// cleanNames keeps the entries with a canonical AAGUID and a non-empty
// cleaned name.
func cleanNames(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		key, ok := canonicalAAGUID(k)
		if !ok {
			continue
		}
		if name := cleanName(v); name != "" {
			out[key] = name
		}
	}
	return out
}

// cleanName makes a provider name safe to show as text: invalid UTF-8
// becomes U+FFFD, control and format characters (including bidirectional
// overrides that could reorder surrounding text) are dropped, whitespace
// runs collapse to one space, and the result is trimmed and capped at
// MaxProviderNameRunes.
func cleanName(s string) string {
	var b strings.Builder
	runes, space := 0, false
	for _, r := range strings.ToValidUTF8(s, string(utf8.RuneError)) {
		switch {
		case unicode.IsSpace(r):
			space = b.Len() > 0
			continue
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			continue
		}
		if space {
			if runes+1 >= MaxProviderNameRunes {
				break
			}
			b.WriteByte(' ')
			runes++
			space = false
		}
		if runes >= MaxProviderNameRunes {
			break
		}
		b.WriteRune(r)
		runes++
	}
	return b.String()
}
