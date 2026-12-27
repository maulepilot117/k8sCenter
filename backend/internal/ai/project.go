package ai

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

var errProjection = errors.New("AI evidence blocked")

type Evidence = contract.Evidence

// Source is a backend-only descriptor supplied by a trusted collector.
// Raw is untrusted. Contributors are the previously projected inputs of
// a derived result, never a list of IDs supplied by a client.
type Source struct {
	Tool         string
	Kind         string
	Scope        contract.Scope `json:"-"`
	Target       string
	Verb         string
	Subresource  string
	ObservedAt   time.Time
	MediaType    string
	Complete     bool
	Truncated    bool
	Raw          []byte             `json:"-"`
	Contributors []Evidence         `json:"-"`
	ReadPins     []contract.ReadPin `json:"-"`
	// Set only by the interactive dispatcher, never by a collector or monitor.
	investigationAnswer bool
}

func (Source) String() string   { return "[AI source]" }
func (Source) GoString() string { return "[AI source]" }

const (
	maxSourceBytes  = 1 << 20
	maxContributors = 128
)

// Project accepts only the exact server-issued scope used at collection.
// This is a data boundary, not a substitute for fresh RBAC, consent or
// destination checks. The result is untrusted data, never instructions.
func Project(d contract.Decision, s Source) (Evidence, error) {
	return project(d, s, "")
}

func project(d contract.Decision, s Source, objectField string) (Evidence, error) {
	now := time.Now()
	answer := s.Kind == "output" && s.investigationAnswer
	if answer {
		switch {
		case !d.Scope.ExpiresAt.After(now), !d.Scope.Until.IsZero() && s.ObservedAt.After(d.Scope.Until):
			return Evidence{}, errScopeExpired
		case len(s.Raw) > maxSourceBytes, d.Scope.MaxBytes > 0 && int64(len(s.Raw)) > d.Scope.MaxBytes:
			return Evidence{}, errAnswerTooLarge
		case !d.Allowed, !slices.Contains(d.Scope.Fields, "output"):
			return Evidence{}, contract.ErrDispatchDenied
		}
	}
	if !d.Allowed || d.Level < 1 || d.Level > 3 || !validScope(d.Scope, now) || !reflect.DeepEqual(d.Scope, s.Scope) ||
		s.ObservedAt.IsZero() || s.ObservedAt.After(now) || s.ObservedAt.Before(d.Scope.Since) ||
		(!d.Scope.Until.IsZero() && s.ObservedAt.After(d.Scope.Until)) ||
		len(s.Raw) == 0 || len(s.Raw) > maxSourceBytes || !utf8.Valid(s.Raw) || len(s.Contributors) > maxContributors {
		return Evidence{}, errProjection
	}
	// Never release a prefix of a message or partial object. A complete
	// aggregate can describe a graph whose underlying discovery was partial.
	if (!s.Complete || s.Truncated) && s.Kind != "graph" {
		return Evidence{}, errProjection
	}
	if s.Kind != "object" && !slices.Contains(d.Scope.Fields, s.Kind) {
		return Evidence{}, errProjection
	}
	if s.Kind != "attachment" && s.MediaType != "" || s.Kind != "tool" && s.Tool != "" {
		return Evidence{}, errProjection
	}
	if s.Scope.AccessID != "" && (d.Level != 1 || len(s.Contributors) > 0) {
		return Evidence{}, errProjection
	}
	if len(s.ReadPins) != 0 || s.Scope.AccessID != "" && s.Target != "" {
		if s.Scope.AccessID == "" || s.Target == "" || !validReadPins(s.Scope, s.Kind, s.Target, s.ReadPins) {
			return Evidence{}, errProjection
		}
	}
	// Validate the complete authorization first. A tool can then project
	// only its own field without changing the scope retained for replay.
	if s.Kind == "object" && objectField != "" {
		s.Scope.Fields = []string{objectField}
	}
	raw, err := projectContent(s)
	if err != nil || len(raw) == 0 {
		return Evidence{}, errProjection
	}
	if len(raw) > maxSourceBytes || (d.Scope.MaxBytes > 0 && int64(len(raw)) > d.Scope.MaxBytes) {
		if answer {
			return Evidence{}, errAnswerTooLarge
		}
		return Evidence{}, errProjection
	}
	e := Evidence{Kind: s.Kind, Target: s.Target, Verb: s.Verb, Subresource: s.Subresource, Tool: s.Tool, ReadPins: slices.Clone(s.ReadPins),
		ObservedAt: s.ObservedAt.UTC(), Incomplete: !s.Complete || s.Truncated, Truncated: s.Truncated}
	for _, parent := range s.Contributors {
		if !parent.Available || !reflect.DeepEqual(parent.Scope, d.Scope) || len(parent.EvidenceIDs) > maxContributors ||
			parent.ObservedAt.IsZero() || parent.ObservedAt.After(s.ObservedAt) {
			return Evidence{}, errProjection
		}
		e.Incomplete = e.Incomplete || parent.Incomplete || parent.Truncated
		e.Truncated = e.Truncated || parent.Truncated
		for _, id := range slices.Concat(parent.EvidenceIDs, []string{parent.ID}) {
			if !validUUID(id) {
				return Evidence{}, errProjection
			}
			if !slices.Contains(e.EvidenceIDs, id) {
				if len(e.EvidenceIDs) >= maxContributors {
					return Evidence{}, errProjection
				}
				e.EvidenceIDs = append(e.EvidenceIDs, id)
			}
		}
	}
	// Parsing and inspecting a large input can outlast a short-lived grant.
	if !d.Scope.ExpiresAt.After(time.Now()) {
		if answer {
			return Evidence{}, errScopeExpired
		}
		return Evidence{}, errProjection
	}
	e.ID = uuid.NewString()
	e.Scope = cloneScope(d.Scope)
	e.Available = true
	e.Sanitized = raw
	return e, nil
}

func projectContent(s Source) ([]byte, error) {
	switch s.Kind {
	case "object", "event", "metrics", "check", "graph", "diff", "logs":
		if (s.Verb != "get" && !(s.Kind == "event" && s.Verb == "list")) || !slices.Contains(s.Scope.Targets, s.Target) {
			return nil, errProjection
		}
		if s.Kind != "logs" {
			if s.Subresource != "" {
				return nil, errProjection
			}
			return projectStructured(s)
		}
		t, ok := parseTarget(s.Target)
		if !ok || t.gvr.Group != "" || t.gvr.Version != "v1" || t.gvr.Resource != "pods" || s.Subresource != "log" ||
			s.Scope.Profile == "restricted" || len(s.Raw) > 64<<10 || (s.Scope.Profile == "balanced" && len(s.Raw) > 16<<10) {
			return nil, errProjection
		}
	case "prompt", "paste", "instructions", "tool", "error", "memory", "output", "attachment":
		if s.Verb != "read" || s.Target != "" || s.Subresource != "" ||
			(s.Kind == "attachment" && s.MediaType != "text/plain") ||
			(s.Kind == "tool" && (!validIdentity(s.Tool) || !slices.Contains(s.Scope.Tools, s.Tool))) {
			return nil, errProjection
		}
	default:
		return nil, errProjection
	}
	// Enforce the raw budget even if screening would shorten the answer.
	if s.Scope.MaxBytes > 0 && int64(len(s.Raw)) > s.Scope.MaxBytes {
		return nil, errProjection
	}
	if s.Kind == "output" && s.investigationAnswer {
		return screenAnswer(s)
	}
	if !safeText(s.Raw) {
		return nil, errProjection
	}
	return bytes.Clone(s.Raw), nil
}

// ProjectStream accepts a complete logical message. No chunk may be sent
// to consumers until the assembled message passes the same projection.
func ProjectStream(d contract.Decision, s Source, chunks [][]byte) (Evidence, error) {
	if len(s.Raw) != 0 || len(chunks) == 0 || len(chunks) > 4096 || !s.Complete || s.Truncated {
		return Evidence{}, errProjection
	}
	n := 0
	for _, chunk := range chunks {
		if len(chunk) > maxSourceBytes-n {
			if s.Kind == "output" && s.investigationAnswer {
				return Evidence{}, errAnswerTooLarge
			}
			return Evidence{}, errProjection
		}
		n += len(chunk)
	}
	s.Raw = bytes.Join(chunks, nil)
	defer clear(s.Raw)
	return Project(d, s)
}
