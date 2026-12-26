package ai

import (
	"bytes"
	"regexp"
	"strings"
)

// An exact pin can explain a long run, never a credential prefix, assignment,
// manifest or disallowed character. Don't grant exceptions for normalized,
// case-folded or embedded variants of the pin.
func approvedRun(text string, original []byte, start, end int, identifiers map[string]bool) bool {
	run := text[start:end]
	if len(identifiers) == 0 || len(text) != len(original) || !identifiers[string(original[start:end])] || !strings.EqualFold(string(original[start:end]), run) {
		return false
	}
	if start > 0 && !strings.ContainsRune(" \t\r\n(`'\"[*", rune(text[start-1])) {
		return false
	}
	if end < len(text) && text[end] == '.' {
		end++
	}
	return end == len(text) || strings.ContainsRune(" \t\r\n)`'\"]*,;:!?", rune(text[end]))
}

// Only whole, value-free statements qualify. A free-form continuation,
// assignment, quoted value or even a second sentence is still screened.
var referenceLine = regexp.MustCompile(`(?im)^[ \t]*(?:[-*] )?(?:(?:check|verify|inspect) (?:the )?(?:kubernetes secrets?|secret references?|service account tokens?|imagepullsecrets)|(?:a |the )?kubernetes secret is (?:missing|unavailable|required))[.!]?[ \t]*\r?$`)

// A standalone final assignment has a bounded end. Do not guess where a
// wrapped, quoted, escaped or multi-word value ends. Never return a marker
// alone, or salvage a prefix from a partial provider stream.
var finalAssignment = regexp.MustCompile(`(?i)^(?:authorization:[ \t]*bearer[ \t]+|(?:password|api[_-]?key|access[_-]?token)[ \t]*[:=][ \t]*)[a-z0-9_+./-]+={0,2}$`)

func screenAnswer(s Source) ([]byte, error) {
	ids := make(map[string]bool)
	for _, pin := range s.Scope.Targets {
		if focus := s.Scope.ContextTarget; focus != "" && focus != pin {
			continue
		}
		t, ok := parseTarget(pin)
		if !ok || t.uid == "absent" {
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
	result := s.Raw
	if i := bytes.LastIndexByte(bytes.TrimRight(result, "\r\n"), '\n'); i > 0 && finalAssignment.Match(bytes.TrimRight(result[i+1:], "\r\n")) && len(bytes.TrimSpace(result[:i])) > 0 {
		result = append(bytes.Clone(result[:i+1]), "[Sensitive value removed]"...)
	}
	// Keep the original prose for display. Only the inspection copy omits
	// known references. Inspect everything together, including redaction text.
	view := referenceLine.ReplaceAll(result, []byte("reference"))
	if !inspectText(view, ids) {
		return nil, errProjection
	}
	return bytes.Clone(result), nil
}
