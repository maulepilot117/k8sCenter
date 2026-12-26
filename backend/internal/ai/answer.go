package ai

import (
	"bytes"
	"regexp"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// An exact pin can explain a long run, never a credential prefix, assignment,
// manifest or disallowed character. Don't grant exceptions for normalized,
// case-folded or embedded variants of the pin.
var answerWord = regexp.MustCompile("[^ \t\r\n()`'\"\\[\\]*,;:!?]+")

func approvedRun(word []byte, identifiers map[string]bool) bool {
	return identifiers[strings.TrimSuffix(string(word), ".")]
}

// Only whole, value-free statements qualify. A free-form continuation,
// assignment, quoted value or even a second sentence is still screened.
var referenceLine = regexp.MustCompile(`(?i)^[ \t]*(?:[-*] )?(?:(?:check|verify|inspect) (?:the )?(?:kubernetes secrets?|secret references?|service account tokens?|imagepullsecrets)|(?:a |the )?kubernetes secret is (?:missing|unavailable|required))[.!]?[ \t]*$`)

// A standalone final assignment has a bounded end. Do not guess where a
// wrapped, quoted, escaped or multi-word value ends. Never return a marker
// alone, or salvage a prefix from a partial provider stream.
var finalAssignment = regexp.MustCompile(`(?i)^(?:authorization:[ \t]*bearer[ \t]+|(?:password|api[_-]?key|access[_-]?token)[ \t]*[:=][ \t]*)([a-z0-9_+./-]+={0,2})$`)

func screenAnswer(s Source) ([]byte, error) {
	ids := make(map[string]bool)
	for _, pin := range s.Scope.Targets {
		if focus := s.Scope.ContextTarget; focus != "" && focus != pin {
			continue
		}
		t, ok := parseTarget(pin)
		if !ok || t.uid == "absent" || !inspectText([]byte(t.name), false) {
			continue
		}
		ids[t.name] = true
		ids[t.namespace+"/"+t.name] = true
		ids[t.gvr.Resource+"/"+t.name] = true
		if kind := projectedKinds[t.gvr.GroupVersion().String()+"/"+t.gvr.Resource]; kind != "" {
			ids[kind+"/"+t.name] = true
			ids[strings.ToLower(kind)+"/"+t.name] = true
		}
		ids[pin] = true
	}
	// Only consider the last line. An apparent reference followed by an
	// assignment on another line must not lose its credential label.
	result, view := s.Raw, s.Raw
	trimmed := bytes.TrimRight(s.Raw, "\r\n")
	start := bytes.LastIndexByte(trimmed, '\n') + 1
	last := trimmed[start:]
	assignment := finalAssignment.FindSubmatch(last)
	if assignment != nil && len(bytes.TrimSpace(trimmed[:start])) > 0 {
		result = append(bytes.Clone(trimmed[:start]), "[Sensitive value removed]"...)
		view = result
	} else if referenceLine.Match(last) {
		view = append(bytes.Clone(trimmed[:start]), "reference"...)
	}
	// Check all syntax on the original identifiers. Then repeat strict
	// inspection with exact whole identifiers masked for the length rule.
	// Match before normalization so dotted names and unrelated Unicode
	// cannot cause a partial match or change the offsets.
	if !inspectText(view, false) {
		return nil, errProjection
	}
	if assignment != nil {
		// Never keep another copy of the value, even split by punctuation.
		key := inspectionKey(strings.ToLower(norm.NFKD.String(string(assignment[1]))))
		if key == "" || strings.Contains(inspectionKey(strings.ToLower(norm.NFKD.String(string(view)))), key) {
			return nil, errProjection
		}
	}
	masked := answerWord.ReplaceAllFunc(view, func(word []byte) []byte {
		if len(word) >= 28 && approvedRun(word, ids) {
			return []byte("resource")
		}
		return word
	})
	if !safeText(masked) {
		return nil, errProjection
	}
	return bytes.Clone(result), nil
}
