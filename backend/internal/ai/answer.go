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

// Disambiguate plain words only. Leave quoted and compound keys, encoded
// spellings, headers and assignments intact for the compact credential scan.
var answerReference = regexp.MustCompile(`(?i)(?:^|[ \t\r\n(*])(metadata|basic|(?:imagepull)?secrets?|service account tokens?)\b`)

// Accept prose and list headings, but not inline objects or indented YAML.
var metadataHeading = regexp.MustCompile(`^:\*{0,2}(?:\s*$|(?:[ \t]+|[ \t]*\r?\n)[-*\pL\pN][^\s:=]*(?:$|\s+(?:$|[^\s:=])))`)

// Require the whole reference to end, including any qualifier. Stopping at
// the first word after "for" or "in" would hide the credential label before
// an assignment. Only sentence punctuation can introduce more prose.
var answerContinuation = regexp.MustCompile(`(?i)^` +
	`(?: (?:and|or) (?:(?:any|all|the) )?(?:referenced )?(?:configmaps?|(?:imagepull)?secrets?|service account tokens?))?` +
	`(?: (?:references?|(?:is|are) (?:missing|unavailable|required)))?` +
	`(?: (?:(?:before|after) [a-z]{1,24}ing (?:the )?[a-z]{1,32}|(?:in|for|from|with) [a-z][a-z0-9-]{0,62}))?` +
	`(?:[.!?]?\s*$|[.!?]\s+(?:[-*#]+[ \t]+)?(?:[\pL\pN\[]|\*\*[\pL][\pL\pN-]{0,31}\*\*[ \t]+[\pL\pN]))`)

// Basic authentication accepts even very short credentials. Only treat
// Basic as an adjective before a recognizable diagnostic noun.
var basicModifier = regexp.MustCompile(`(?i)^[ \t]+(?:health|checks?|diagnostics?|troubleshooting|status|configuration|connectivity|readiness|networking)(?:$|[.!?;,]|\s)`)

func answerView(raw []byte) ([]byte, int) {
	view := bytes.Clone(raw)
	firstReference := -1
	for rest := raw; len(rest) > 0; {
		match := answerReference.FindSubmatchIndex(rest)
		if match == nil {
			break
		}
		start := len(raw) - len(rest) + match[2]
		word := strings.ToLower(string(rest[match[2]:match[3]]))
		rest = rest[match[1]:]
		switch word {
		case "metadata":
			if !metadataHeading.Match(rest) {
				continue
			}
		case "basic":
			if !basicModifier.Match(rest) {
				continue
			}
		default:
			if !answerContinuation.Match(rest) {
				continue
			}
			if firstReference < 0 {
				firstReference = start
			}
		}
		// Keep offsets, token lengths and delimiters intact. Only the
		// inspection copy changes, never the text returned to the user.
		for i := start; i < len(raw)-len(rest); i++ {
			if view[i] != ' ' {
				view[i] = 'x'
			}
		}
	}
	return view, firstReference
}

// Values can precede or follow a credential reference. Exempt only a
// completed small numeric count before the first reference.
var answerMetric = regexp.MustCompile(`(?i)(?:^|[.!?]\s+)current value: [0-9]{1,3}\.\s`)

func answerValueLabel(view []byte, firstReference int) bool {
	prefix := answerMetric.ReplaceAllLiteral(view[:firstReference], nil)
	text := append(prefix, view[firstReference:]...)
	key := inspectionKey(strings.ToLower(norm.NFKD.String(string(text))))
	return strings.Contains(key, "value") || strings.Contains(key, "content")
}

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
	const marker = "[Sensitive value removed]"
	result := s.Raw
	trimmed := bytes.TrimRight(s.Raw, "\r\n")
	start := bytes.LastIndexByte(trimmed, '\n') + 1
	last := trimmed[start:]
	assignment := finalAssignment.FindSubmatch(last)
	if assignment != nil && len(bytes.TrimSpace(trimmed[:start])) > 0 {
		result = append(bytes.Clone(trimmed[:start]), marker...)
	}
	// Check all syntax on the original identifiers. Then repeat strict
	// inspection with exact whole identifiers masked for the length rule.
	// Match before normalization so dotted names and unrelated Unicode
	// cannot cause a partial match or change the offsets.
	view, firstReference := answerView(result)
	if !inspectText(view, false) {
		return nil, errProjection
	}
	valueView := view
	if assignment != nil {
		valueView = bytes.TrimSuffix(view, []byte(marker))
		// Never keep another copy of the value, even split by punctuation.
		key := inspectionKey(strings.ToLower(norm.NFKD.String(string(assignment[1]))))
		if key == "" || strings.Contains(inspectionKey(strings.ToLower(norm.NFKD.String(string(result)))), key) {
			return nil, errProjection
		}
	}
	if firstReference >= 0 && answerValueLabel(valueView, firstReference) {
		return nil, errProjection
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
