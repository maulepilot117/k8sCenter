package yaml

import (
	"bytes"
	"errors"
	"fmt"

	"go.yaml.in/yaml/v2" // the parser sigs.k8s.io/yaml converts with
)

const (
	// MaxBodySize is the maximum allowed YAML body size (2 MB).
	MaxBodySize = 2 << 20

	// MaxDocumentCount is the maximum number of documents in a multi-doc YAML.
	MaxDocumentCount = 100

	// MaxItems caps the YAML items in one document, as the parser builds a node
	// of a hundred or more bytes for each. A 1 MiB ConfigMap of JSON has about
	// 100,000.
	MaxItems = 200_000

	// maxAliasGrowth is how much larger than its text a document may become
	// once its aliases are expanded.
	maxAliasGrowth = 4 << 20

	// maxParsedSize caps the JSON all documents of one body expand to.
	maxParsedSize = 16 << 20
)

var (
	ErrTooManyItems   = fmt.Errorf("document has more than %d items", MaxItems)
	errAliasExpansion = errors.New("aliases expand to too much data, possible YAML bomb")
)

// unsafeTags are YAML language-specific tags that can trigger code execution
// in unsafe parsers. Go's yaml libraries don't execute these, but we reject
// them as defense-in-depth.
var unsafeTags = []string{
	"!!python/",
	"!!ruby/",
	"!!perl/",
	"!!java/",
	"!!js/",
	"!!php/",
	"!!bash/",
}

// CheckSecurity performs pre-parse security validation on raw YAML bytes.
// It checks for:
//   - Body size exceeding MaxBodySize
//   - Unsafe YAML tags (code execution prevention)
//
// YAML bombs are caught per document by CheckDocument, which measures the real
// expansion, so values containing & or * (URLs, glob patterns) pass.
func CheckSecurity(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("empty YAML body")
	}
	if len(data) > MaxBodySize {
		return fmt.Errorf("YAML body exceeds maximum size of %d bytes", MaxBodySize)
	}

	if err := CheckUnsafeTags(data); err != nil {
		return err
	}

	return nil
}

// CheckItems fails with ErrTooManyItems if the YAML document doc could hold
// more than MaxItems items, without parsing it.
func CheckItems(doc []byte) error {
	if yamlItems(doc) > MaxItems {
		return ErrTooManyItems
	}
	return nil
}

// yamlItems counts the characters in doc that can start or separate an item.
// It does not track quotes, so text with a bracket before its commas counts too
// high, but the parser builds at most about two nodes for each one counted.
func yamlItems(doc []byte) int {
	n, seps, bare := 0, 0, 0
	for i, c := range doc {
		switch c {
		case '[', '{':
			seps++
		case ',': // separates only inside brackets
			if seps > 0 {
				seps++
			}
		case '-', '?', ':':
			// Indicators before white space, which for the parser includes the
			// non-ASCII line breaks NEL, LS and PS.
			if i+1 == len(doc) || doc[i+1] <= ' ' || doc[i+1] >= 0x80 {
				n++
			} else if c != '-' {
				bare++ // also one inside brackets, at most once per separator
			}
		}
	}
	return n + seps + min(bare, seps)
}

// JSONItems counts the separators outside strings in b, which must be JSON.
func JSONItems(b []byte) int {
	n, quoted := 0, false
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == ',' || c == '[' || c == '{' || c == ':'):
			n++
		}
	}
	return n
}

// CheckDocument bounds the memory one YAML document takes to convert to JSON:
// CheckItems, then the size its aliases expand to. Call it before converting,
// as the conversion writes every alias out in full. A document that does not
// parse passes: converting it fails the same way.
func CheckDocument(doc []byte) error {
	if err := CheckItems(doc); err != nil {
		return err
	}
	if bytes.IndexByte(doc, '&') < 0 || bytes.IndexByte(doc, '*') < 0 {
		return nil
	}
	// Decoding shares aliased strings, and the parser limits how many aliased
	// items it copies, so this stays small where the JSON would not.
	var v any
	if yaml.Unmarshal(doc, &v) != nil {
		return nil
	}
	budget := len(doc) + maxAliasGrowth
	if !fits(v, &budget) {
		return errAliasExpansion
	}
	return nil
}

// fits takes the size of v off budget, reporting whether it was enough.
func fits(v any, budget *int) bool {
	*budget--
	switch t := v.(type) {
	case string:
		*budget -= len(t)
	case []any:
		for _, e := range t {
			if !fits(e, budget) {
				return false
			}
		}
	case map[any]any:
		for k, e := range t {
			if !fits(k, budget) || !fits(e, budget) {
				return false
			}
		}
	}
	return *budget >= 0
}

// CheckUnsafeTags scans raw YAML bytes, of any size, for language-specific tags that could
// trigger code execution in unsafe parsers.
func CheckUnsafeTags(data []byte) error {
	lower := bytes.ToLower(data)
	for _, tag := range unsafeTags {
		if bytes.Contains(lower, []byte(tag)) {
			return fmt.Errorf("unsafe YAML tag detected: %s", tag)
		}
	}
	return nil
}
