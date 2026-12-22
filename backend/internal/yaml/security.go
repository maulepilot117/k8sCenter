package yaml

import (
	"bytes"
	"errors"
	"fmt"
	"io"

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

	// maxParsedItems caps the items in them, as an empty map takes 3 bytes of
	// JSON and about 70 of memory.
	maxParsedItems = 2 * MaxItems

	// maxDepth is the nesting encoding/json and the YAML parser accept. The
	// parser does not apply it across aliases.
	maxDepth = 10_000
)

var (
	ErrTooManyItems   = fmt.Errorf("document has more than %d items", MaxItems)
	errAliasExpansion = errors.New("aliases expand to too much data, possible YAML bomb")
	errComplexKey     = errors.New("a list or mapping cannot be a map key")
	errTooDeep        = fmt.Errorf("aliases nest deeper than %d levels", maxDepth)
	errTrailing       = errors.New("unexpected content after the end of the document")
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
// The parser builds at most about two nodes for each one counted. Commas count
// only where a bracket may be open: flowEnd finds where most of them close, and
// after one it is unsure of, or in UTF-16, which it cannot read, every comma counts.
func yamlItems(doc []byte) int {
	n, seps, bare := 0, 0, 0
	// A bracket is open for good, or until end.
	open, end := bytes.HasPrefix(doc, []byte("\xff\xfe")) || bytes.HasPrefix(doc, []byte("\xfe\xff")), 0
	for i, c := range doc {
		switch c {
		case '[', '{':
			seps++
			if !open && i >= end {
				size := flowEnd(doc[i:])
				open, end = size == 0, i+size
			}
		case ',': // separates only inside brackets
			if open || i < end {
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

// flowEnd returns the length of the flow collection b starts with, or 0 if
// anything in it leaves room for doubt. b may be plain text instead, where its
// brackets mean nothing, so the span must open no bracket under either reading:
// that is why a quoted bracket, comment, tag, escape or explicit key gives up.
func flowEnd(b []byte) int {
	depth := 0
	start := true // where a quote starts a quoted string
	for i := 0; i < len(b); i++ {
		switch c := b[i]; c {
		case '[', '{':
			depth++
			start = true
		case ']', '}':
			if depth--; depth == 0 { // of the wrong kind, it fails to parse
				return i + 1
			}
			start = false
		case ',':
			start = true
		case ':':
			afterQuote := b[i-1] == '"' || b[i-1] == '\''
			start = afterQuote || i+1 < len(b) && (b[i+1] == ' ' || b[i+1] == '\n')
		case ' ', '\t', '\r', '\n':
		case '"', '\'':
			size := bytes.IndexByte(b[i+1:], c)
			if !start || size < 0 || bytes.ContainsAny(b[i+1:i+1+size], `[]{}\`) {
				return 0
			}
			i += size + 1
			start = false
		case '#', '!', '?': // the parser takes the bracket in "[?]" for the key
			return 0
		default:
			start = false
		}
	}
	return 0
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

// DecodeDocument decodes the YAML document doc into v. Unlike yaml.Unmarshal,
// which reads one value and ignores the rest, it fails if another follows.
func DecodeDocument(doc []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(doc))
	err := dec.Decode(v)
	if err == io.EOF {
		return nil
	}
	var wrongType *yaml.TypeError
	if err != nil && !errors.As(err, &wrongType) {
		return err
	}
	for {
		var more anyValue
		if restErr := dec.Decode(&more); restErr == io.EOF {
			return err
		} else if restErr != nil || more {
			return errTrailing
		}
	}
}

// anyValue becomes true when decoded from anything but null.
type anyValue bool

func (a *anyValue) UnmarshalYAML(func(any) error) error {
	*a = true
	return nil
}

// CheckDocument bounds the memory one YAML document takes to convert to JSON:
// CheckItems, then the size its aliases expand to. Call it before converting,
// as the conversion writes every alias out in full, in errors too. It also
// refuses a second value, which the conversion would silently drop.
func CheckDocument(doc []byte) error {
	if err := CheckItems(doc); err != nil {
		return err
	}
	if bytes.IndexByte(doc, '&') < 0 || bytes.IndexByte(doc, '*') < 0 {
		return DecodeDocument(doc, new(anyValue))
	}
	var size expandedSize
	if err := DecodeDocument(doc, &size); err != nil {
		return err
	}
	if size.bytes > len(doc)+maxAliasGrowth {
		return errAliasExpansion
	}
	return nil
}

// expandedSize is decoded from a YAML value as its size and depth with every
// alias written out. An anchor is decoded before its aliases, so failing past
// maxDepth keeps the recursion below about twice that. Decoding shares aliased text and the parser limits how many
// aliased items it visits, so this is cheap where the expansion is not.
type expandedSize struct{ bytes, depth int }

func (s *expandedSize) UnmarshalYAML(unmarshal func(any) error) error {
	*s = expandedSize{bytes: 1}
	var wrongType *yaml.TypeError
	var text string
	err := unmarshal(&text)
	if err == nil || !errors.As(err, &wrongType) {
		s.bytes += len(text)
		return err
	}
	// Pointers, so that equal keys and nulls are not lost from the sum.
	var fields map[*scalarSize]*expandedSize
	err = unmarshal(&fields)
	if err == nil || !errors.As(err, &wrongType) {
		for k, v := range fields {
			if k != nil {
				s.bytes += int(*k)
			}
			s.add(v)
		}
		return s.checkDepth(err)
	}
	var list []*expandedSize
	err = unmarshal(&list)
	for _, v := range list {
		s.add(v)
	}
	return s.checkDepth(err)
}

// add counts child, nil for a null, as an entry of s.
func (s *expandedSize) add(child *expandedSize) {
	if child != nil {
		s.bytes += child.bytes
		s.depth = max(s.depth, child.depth+1)
	}
}

func (s *expandedSize) checkDepth(err error) error {
	if s.depth >= maxDepth {
		return errTooDeep
	}
	return err
}

// scalarSize is the size of a map key. JSON has no list or map keys, and
// the parser's error for one writes it out in full.
type scalarSize int

func (s *scalarSize) UnmarshalYAML(unmarshal func(any) error) error {
	var text string
	if unmarshal(&text) != nil {
		return errComplexKey
	}
	*s = scalarSize(len(text))
	return nil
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
