// Package provider defines the backend boundary for a single authorized
// attempt. It neither grants consent nor resolves destinations or credentials.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type Adapter interface {
	Models(ctx context.Context, r ai.Route) ([]ai.Model, error)
	Stream(ctx context.Context, r ai.Route, q contract.Request, emit func(contract.Delta) error) (contract.Usage, error)
}

const (
	maxRequestBytes  = 1 << 20
	maxResponseBytes = 4 << 20
	maxDuration      = 2 * time.Minute
)

var (
	errRejected = errors.New("AI provider request rejected")
	errProvider = errors.New("AI provider call failed")
	errEmission = errors.New("AI provider stream stopped")
)

// Only these fields reach the serializer. The model is pinned by the route.
type wireRequest struct {
	Model           string
	Messages        []contract.Message
	EvidenceIDs     []string
	Tools           []contract.ToolSchema
	MaxOutputTokens int64
	ResponseSchema  json.RawMessage
}

// Protocols encode the exact body (including output cap) before I/O. open
// performs ONE context-bound exchange on the approved transport, with SDK
// retries, redirects and fallback disabled. A nil body means model discovery.
// The returned reader must expose decompressed bytes and honor cancellation.
// Decoders are synchronous. stream returns final usage for the wrapper to emit.
type protocol interface {
	encode(wireRequest) ([]byte, error)
	open(context.Context, ai.Route, []byte) (io.ReadCloser, error)
	models(io.Reader) ([]ai.Model, error)
	stream(io.Reader, func(contract.Delta) error) (contract.Usage, error)
}

type boundedAdapter struct {
	investigation bool
	synthetic     bool
	model         ai.Model
	protocol      protocol
	route         ai.Route
	decision      contract.Decision
	max           contract.Usage
	contextTokens int64
	tools         bool
	structured    bool
	timeout       time.Duration
	responseBytes int64
}

var _ Adapter = (*boundedAdapter)(nil)

// Construct per attempt from the current decision, resolved route, verified
// model capabilities and reservation. max.InputTokens is a trusted upper
// bound for this exact serialized request including provider framing.
func newBoundedAdapter(p protocol, r ai.Route, m ai.Model, d contract.Decision, max contract.Usage) *boundedAdapter {
	s := &d.Scope
	s.Groups = slices.Clone(s.Groups)
	s.Namespaces = slices.Clone(s.Namespaces)
	s.Targets = slices.Clone(s.Targets)
	s.Tools = slices.Clone(s.Tools)
	s.Fields = slices.Clone(s.Fields)
	a := &boundedAdapter{model: copyModel(m), protocol: p, route: r, decision: d, max: max, timeout: maxDuration, responseBytes: maxResponseBytes}
	if m.ID == r.Model && m.Streaming != nil && *m.Streaming && m.ContextLimit != nil {
		a.contextTokens = *m.ContextLimit
		a.tools = m.Tools != nil && *m.Tools
		a.structured = m.StructuredOutput != nil && *m.StructuredOutput
	}
	return a
}

// Probe sends only this fixed prompt. No caller-provided content, tools or
// cluster evidence can enter the synthetic request. Unknown capabilities
// remain disabled on the original adapter. Use a fresh attempt for discovery.
func Probe(ctx context.Context, a Adapter, r ai.Route, model string) (ai.Model, error) {
	p, ok := a.(interface{ probeAdapter() *boundedAdapter })
	if !ok || model == "" || r.Model != model {
		return ai.Model{}, errRejected
	}
	base := p.probeAdapter()
	if base == nil || base.route != r || base.model.ID != model || base.model.Streaming != nil && !*base.model.Streaming ||
		base.decision.Scope.AccessID != "" || base.decision.Scope.AccessRev != 0 || base.decision.Scope.ReadPrincipal != "" {
		return ai.Model{}, errRejected
	}
	trial := *base
	trial.synthetic = true
	trial.contextTokens = trial.max.Tokens()
	if base.model.ContextLimit != nil {
		trial.contextTokens = *base.model.ContextLimit
	}
	q := contract.Request{Scope: trial.decision.Scope, Messages: []contract.Message{{Role: "user", Content: "Reply with exactly OK."}}, MaxOutputTokens: min(trial.max.OutputTokens, 128)}
	var gotText, stopped bool
	u, err := trial.Stream(ctx, r, q, func(d contract.Delta) error {
		switch d.Kind {
		case "text":
			gotText = gotText || strings.TrimSpace(d.Text) != ""
		case "finish":
			stopped = d.Text == "stop"
		case "usage":
		default:
			return errRejected
		}
		return nil
	})
	if err != nil {
		return ai.Model{}, err
	}
	if !gotText || !stopped {
		return ai.Model{}, errProvider
	}
	m := copyModel(base.model)
	m.Streaming = new(true)
	if u.InputKnown && u.OutputKnown && (m.UsageSupport == nil || *m.UsageSupport) {
		m.UsageSupport = new(true)
	}
	return m, nil
}

func (a *boundedAdapter) probeAdapter() *boundedAdapter { return a }

func (a *boundedAdapter) start(parent context.Context, r ai.Route) (context.Context, context.CancelFunc, error) {
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	s := a.decision.Scope
	now := time.Now()
	if a.protocol == nil || !a.decision.Allowed || !contract.ValidBudgetScope(s, now) || r != a.route ||
		r.ID != s.RouteID || r.Revision != s.RouteRev || r.Model != s.Model || a.timeout <= 0 || a.responseBytes <= 0 {
		return nil, nil, errRejected
	}
	limit := min(a.timeout, maxDuration)
	if a.investigation {
		parent = ai.WithModelRequest(parent)
		limit = a.timeout
	}
	deadline := now.Add(limit)
	if s.ExpiresAt.Before(deadline) {
		deadline = s.ExpiresAt
	}
	ctx, cancel := context.WithDeadline(parent, deadline)
	return ctx, cancel, nil
}

// Bound raw fields before asking a protocol to allocate a serialized body.
// The exact size including escaping, schemas and framing is checked separately.
func (a *boundedAdapter) encode(q contract.Request) ([]byte, error) {
	if !reflect.DeepEqual(q.Scope, a.decision.Scope) || !a.max.ValidMaximum() ||
		q.MaxOutputTokens <= 0 || q.MaxOutputTokens > a.max.OutputTokens || a.max.InputTokens+q.MaxOutputTokens > a.contextTokens ||
		len(q.Messages) == 0 || len(q.Tools) > 0 && !a.tools {
		return nil, errRejected
	}
	limit := min(int64(maxRequestBytes), a.max.Bytes)
	if q.Scope.MaxBytes > 0 {
		limit = min(limit, q.Scope.MaxBytes)
	}
	left := limit - int64(len(q.ResponseSchema))
	if left < 0 || (len(q.ResponseSchema) > 0 && (!a.structured || !jsonObject(q.ResponseSchema))) {
		return nil, errRejected
	}
	for _, m := range q.Messages {
		left -= int64(len(m.Role)) + int64(len(m.Content))
		if m.Role == "" || left < 0 {
			return nil, errRejected
		}
	}
	if a.investigation && q.Scope.Intent == "chat" && q.Scope.ModelRead() {
		if len(q.EvidenceIDs) != 0 || len(q.Tools) != 0 || len(q.ResponseSchema) != 0 {
			return nil, errRejected
		}
	} else if !a.synthetic && len(q.EvidenceIDs) == 0 {
		return nil, errRejected
	}
	for _, id := range q.EvidenceIDs {
		left -= int64(len(id))
		if left < 0 || strings.TrimSpace(id) == "" {
			return nil, errRejected
		}
	}
	for _, tool := range q.Tools {
		left -= int64(len(tool.Name)) + int64(len(tool.Schema))
		if left < 0 || tool.Name == "" || !slices.Contains(q.Scope.Tools, tool.Name) || !json.Valid(tool.Schema) {
			return nil, errRejected
		}
	}
	body, err := a.protocol.encode(wireRequest{a.route.Model, q.Messages, q.EvidenceIDs, q.Tools, q.MaxOutputTokens, q.ResponseSchema})
	if err != nil || len(body) == 0 || int64(len(body)) > limit {
		return nil, errRejected
	}
	return body, nil
}

// Keep read failures sticky. A decoder must never see the overflow byte or
// mistake a truncated frame for a successful end of stream.
type boundedResponse struct {
	reader io.LimitedReader
	failed bool
}

func (b *boundedResponse) Read(p []byte) (int, error) {
	if b.failed {
		return 0, errProvider
	}
	if b.reader.N == 0 {
		var probe [1]byte
		if _, err := io.ReadFull(b.reader.R, probe[:]); err == io.EOF {
			return 0, io.EOF
		}
		b.failed = true
		return 0, errProvider
	}
	n, err := b.reader.Read(p)
	b.failed = err != nil && err != io.EOF
	return n, err
}

func (a *boundedAdapter) exchange(ctx context.Context, body []byte, decode func(*boundedResponse) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	response, err := a.protocol.open(ctx, a.route, body)
	if response != nil {
		defer response.Close()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || response == nil {
		return providerError(err)
	}
	r := &boundedResponse{reader: io.LimitedReader{R: response, N: min(a.responseBytes, maxResponseBytes)}}
	err = decode(r)
	// The decoder may have stopped at a protocol terminator before EOF.
	if err == nil && ctx.Err() == nil {
		_, err = io.Copy(io.Discard, r)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return providerError(err)
	}
	return nil
}

func (a *boundedAdapter) Models(parent context.Context, r ai.Route) ([]ai.Model, error) {
	ctx, cancel, err := a.start(parent, r)
	if err != nil {
		return nil, err
	}
	defer cancel()
	var models []ai.Model
	err = a.exchange(ctx, nil, func(in *boundedResponse) error {
		var decodeErr error
		models, decodeErr = a.protocol.models(in)
		return decodeErr
	})
	if err != nil {
		return nil, err
	}
	return models, nil
}

func validDelta(q contract.Request, d contract.Delta) bool {
	if d.Usage != nil {
		return false
	}
	switch d.Kind {
	case "finish":
		return d.Proposal == nil && d.EvidenceID == "" && (d.Text == "stop" || d.Text == "tool_calls" || d.Text == "length")
	case "text":
		return d.Proposal == nil && d.EvidenceID == ""
	case "citation":
		return d.Proposal == nil && d.Text == "" && slices.Contains(q.EvidenceIDs, d.EvidenceID)
	case "proposal":
		p := d.Proposal
		return d.Text == "" && d.EvidenceID == "" && p != nil && p.ID != "" && json.Valid(p.Arguments) &&
			slices.ContainsFunc(q.Tools, func(t contract.ToolSchema) bool { return t.Name == p.Name })
	}
	return false
}

func (a *boundedAdapter) Stream(parent context.Context, r ai.Route, q contract.Request, emit func(contract.Delta) error) (contract.Usage, error) {
	ctx, cancel, err := a.start(parent, r)
	if err != nil {
		return contract.Usage{}, err
	}
	defer cancel()
	body, err := a.encode(q)
	if err != nil || emit == nil {
		return contract.Usage{}, errRejected
	}
	// Bind citations and tool names to what was sent, across callbacks.
	q.Tools = slices.Clone(q.Tools)
	q.EvidenceIDs = slices.Clone(q.EvidenceIDs)
	var u contract.Usage
	var stopped error
	var terminal []contract.Delta
	seen := map[string]bool{}
	finished := false
	err = a.exchange(ctx, body, func(in *boundedResponse) error {
		var decodeErr error
		u, decodeErr = a.protocol.stream(in, func(d contract.Delta) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if in.failed || finished || !validDelta(q, d) {
				stopped = errProvider
			} else if d.Kind == "proposal" {
				p := d.Proposal
				if seen[p.ID] || len(seen) >= 128 || !jsonObject(p.Arguments) {
					stopped = errProvider
				} else {
					seen[p.ID] = true
					terminal = append(terminal, d)
				}
			} else if d.Kind == "finish" {
				finished = true
				if (len(seen) > 0) != (d.Text == "tool_calls") {
					stopped = errProvider
				}
				terminal = append(terminal, d)
			} else if emit(d) != nil {
				stopped = errEmission
			}
			if stopped != nil {
				cancel()
			}
			return stopped
		})
		return decodeErr
	})
	if stopped != nil {
		return contract.Usage{}, stopped
	}
	if err != nil {
		return contract.Usage{}, err
	}
	u.Bytes, u.BytesKnown = int64(len(body)), true
	if !u.Fits(a.max) || u.OutputTokens > q.MaxOutputTokens {
		return contract.Usage{}, errProvider
	}
	// Never release tool calls from an incomplete stream, even if its last
	// valid frame ended immediately before a transport or accounting failure.
	for _, d := range terminal {
		if err := ctx.Err(); err != nil {
			return contract.Usage{}, err
		}
		if emit(d) != nil {
			return contract.Usage{}, errEmission
		}
	}
	final := u
	if err := ctx.Err(); err != nil {
		return contract.Usage{}, err
	}
	if emit(contract.Delta{Kind: "usage", Usage: &final}) != nil {
		return contract.Usage{}, errEmission
	}
	if err := ctx.Err(); err != nil {
		return contract.Usage{}, err
	}
	return u, nil
}
