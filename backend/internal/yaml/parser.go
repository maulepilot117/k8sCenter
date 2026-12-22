package yaml

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// NewDocumentReader splits data into YAML documents. The apimachinery reader
// under it drops a last line that has no newline when the line's length is a
// multiple of its 4096-byte buffer, so one is added.
func NewDocumentReader(data []byte) *k8syaml.YAMLReader {
	var r io.Reader = bytes.NewReader(data)
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		r = io.MultiReader(r, strings.NewReader("\n"))
	}
	return k8syaml.NewYAMLReader(bufio.NewReader(r))
}

// ParseMultiDoc splits a multi-document YAML (or JSON) stream into individual
// Kubernetes objects. It uses the document reader from k8s.io/apimachinery,
// which correctly handles --- document separators per the YAML spec, and bounds
// each document before converting it.
//
// Security checks (CheckSecurity) must be called before ParseMultiDoc.
func ParseMultiDoc(data []byte) ([]*unstructured.Unstructured, error) {
	var objects []*unstructured.Unstructured

	parsed, items := 0, 0

	reader := NewDocumentReader(data)
	for {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		var raws []json.RawMessage
		if err == nil {
			raws, err = documentJSON(doc)
		}
		if err != nil {
			return nil, fmt.Errorf("decoding YAML document %d: %w", len(objects)+1, err)
		}

		for _, raw := range raws {
			if parsed += len(raw); parsed > maxParsedSize {
				return nil, fmt.Errorf("YAML expands to more than %d bytes", maxParsedSize)
			}
			if items += JSONItems(raw); items > maxParsedItems {
				return nil, fmt.Errorf("YAML expands to more than %d items", maxParsedItems)
			}

			// Skip empty documents (e.g., "---\n---")
			trimmed := bytes.TrimSpace(raw)
			if len(trimmed) == 0 || string(trimmed) == "null" {
				continue
			}

			obj := &unstructured.Unstructured{}
			if err := json.Unmarshal(raw, &obj.Object); err != nil {
				return nil, fmt.Errorf("parsing document %d: %w", len(objects)+1, err)
			}

			if len(obj.Object) == 0 {
				continue
			}

			if err := validateRequiredFields(obj, len(objects)+1); err != nil {
				return nil, err
			}

			objects = append(objects, obj)

			if len(objects) >= MaxDocumentCount {
				return nil, fmt.Errorf("too many documents: maximum is %d", MaxDocumentCount)
			}
		}
	}

	if len(objects) == 0 {
		return nil, fmt.Errorf("no valid Kubernetes documents found in YAML")
	}

	return objects, nil
}

// documentJSON converts one document to JSON: one value for YAML, one or more
// for a stream of JSON objects, which YAML may follow.
func documentJSON(doc []byte) ([]json.RawMessage, error) {
	var raws []json.RawMessage
	if k8syaml.IsJSONBuffer(doc) {
		dec := json.NewDecoder(bytes.NewReader(doc))
		end := 0
		var err error
		for {
			var raw json.RawMessage
			if err = dec.Decode(&raw); err != nil {
				break // at the end, or at YAML: flow style also starts with a brace
			}
			raws = append(raws, raw)
			end = int(dec.InputOffset())
		}
		if JSONItems(doc[:end]) > MaxItems {
			return nil, ErrTooManyItems
		}
		if err == io.EOF {
			return raws, nil
		}
		doc = doc[end:]
	}
	if err := CheckDocument(doc, new(MaxAliasGrowth)); err != nil {
		return nil, err
	}
	raw, err := sigsyaml.YAMLToJSON(doc)
	return append(raws, raw), err
}

// validateRequiredFields checks that a parsed document has the minimum required
// Kubernetes fields: apiVersion, kind, and metadata.name.
func validateRequiredFields(obj *unstructured.Unstructured, docIndex int) error {
	if obj.GetAPIVersion() == "" {
		return fmt.Errorf("document %d: apiVersion is required", docIndex)
	}
	if obj.GetKind() == "" {
		return fmt.Errorf("document %d: kind is required", docIndex)
	}
	if obj.GetName() == "" && obj.GetGenerateName() == "" {
		return fmt.Errorf("document %d: metadata.name is required", docIndex)
	}
	return nil
}
