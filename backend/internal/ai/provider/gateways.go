package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"mime"
	"net/http"
	"sync/atomic"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type GatewayBinder interface {
	BindGateway(context.Context, contract.Scope, ai.Route, ai.GatewayPolicy, bool) (http.RoundTripper, []byte, error)
}

var _ GatewayBinder = (*ai.ApprovedGateway)(nil)

type gatewayProtocol struct {
	beforeSend func(context.Context, http.RoundTripper, []byte) error
	binder     GatewayBinder
	policy     ai.GatewayPolicy
	model      ai.Model
	scope      contract.Scope
	used       atomic.Bool
}

func newGateway(d Dependencies) (Adapter, error) {
	r := d.Route
	if _, err := ai.GatewayEndpoint(r, d.Gateway, false); err != nil || d.GatewayBinder == nil || d.Binder != nil ||
		d.Identity != (ai.CloudIdentity{}) || r.Kind == "ollama" && !localOllamaModel(r.Model) {
		return nil, errRejected
	}
	m := copyModel(d.Model)
	if d.Override != nil {
		if r.Kind != "custom" || !narrowModel(&m, *d.Override) {
			return nil, errRejected
		}
	}
	p := &gatewayProtocol{binder: d.GatewayBinder, policy: d.Gateway, model: m}
	a := newBoundedAdapter(p, r, m, d.Decision, d.Maximum)
	a.timeout = d.Timeout
	p.scope = a.decision.Scope
	if d.Gateway.Manual {
		return &configuredAdapter{a, copyModel(m)}, nil
	}
	return a, nil
}

// A custom endpoint can disable verified features, never assert new ones.
func narrowModel(m *ai.Model, override ai.Model) bool {
	if m.ID != override.ID {
		return false
	}
	for _, f := range []struct {
		current  **bool
		override *bool
	}{
		{&m.Streaming, override.Streaming}, {&m.Tools, override.Tools},
		{&m.StructuredOutput, override.StructuredOutput}, {&m.UsageSupport, override.UsageSupport},
	} {
		if f.override == nil {
			continue
		}
		if *f.override && (*f.current == nil || !**f.current) {
			return false
		}
		*f.current = new(*f.override)
	}
	if n := override.ContextLimit; n != nil {
		if *n <= 0 || m.ContextLimit == nil || *n > *m.ContextLimit {
			return false
		}
		m.ContextLimit = new(*n)
	}
	return true
}

func (p *gatewayProtocol) encode(q wireRequest) ([]byte, error) {
	if q.Model != p.policy.Model {
		return nil, errRejected
	}
	names := map[string]bool{}
	for _, t := range q.Tools {
		if names[t.Name] {
			return nil, errRejected
		}
		names[t.Name] = true
	}
	if p.policy.Kind == "ollama" {
		return encodeOllama(q)
	}
	raw, err := encodeCompatible(q)
	if err != nil {
		return nil, err
	}
	omitUsage := p.policy.Kind == "lm-studio" || p.model.UsageSupport != nil && !*p.model.UsageSupport
	if p.policy.Kind != "openrouter" && !omitUsage {
		return raw, nil
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		return nil, errRejected
	}
	if omitUsage {
		delete(body, "stream_options")
	}
	if p.policy.Kind == "openrouter" {
		upstream := []string{p.policy.Upstream}
		body["provider"], err = json.Marshal(map[string]any{"only": upstream, "order": upstream, "allow_fallbacks": false, "require_parameters": true})
		if err != nil {
			return nil, errRejected
		}
	}
	return json.Marshal(body)
}

func (p *gatewayProtocol) open(ctx context.Context, r ai.Route, body []byte) (io.ReadCloser, error) {
	discovery := body == nil
	target, err := ai.GatewayEndpoint(r, p.policy, discovery)
	if err != nil || p.used.Swap(true) {
		return nil, errRejected
	}
	tr, key, err := p.binder.BindGateway(ctx, p.scope, r, p.policy, discovery)
	defer clear(key)
	if err != nil || tr == nil || len(key) == 0 || sha256.Sum256(key) != p.policy.CredentialSHA256 {
		return nil, ErrAuthentication
	}
	method, accept := http.MethodPost, "text/event-stream"
	if discovery {
		method, accept = http.MethodGet, "application/json"
	} else if r.Kind == "ollama" {
		accept = "application/x-ndjson"
	}
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, errRejected
	}
	req.Header.Set("Accept", accept)
	if !discovery {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, ch := range key {
		if ch < 33 || ch > 126 {
			return nil, ErrAuthentication
		}
	}
	switch p.policy.Auth {
	case "none":
		if !bytes.Equal(key, []byte("no-auth")) {
			return nil, ErrAuthentication
		}
	case "virtual", "bearer":
		req.Header.Set("Authorization", "Bearer "+string(key))
	case "x-api-key":
		req.Header.Set("X-Api-Key", string(key))
	default:
		return nil, ErrAuthentication
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.beforeSend != nil {
		if err := p.beforeSend(ctx, tr, body); err != nil {
			return nil, err
		}
	}
	res, err := tr.RoundTrip(req)
	if res == nil || res.Body == nil {
		return nil, errProvider
	}
	media, _, mediaErr := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err == nil && res.StatusCode == 200 && mediaErr == nil && media == accept && res.Header.Get("Content-Encoding") == "" {
		return res.Body, nil
	}
	defer res.Body.Close()
	if err != nil {
		return nil, errProvider
	}
	if discovery && (res.StatusCode == 404 || res.StatusCode == 405 || res.StatusCode == 501) {
		return nil, ErrDiscoveryUnsupported
	}
	if r.Kind == "litellm" && liteLLMBudgetError(res.StatusCode, res.Body) {
		return nil, contract.ErrBudgetExceeded
	}
	return nil, gatewayError(res.StatusCode)
}

// LiteLLM can report a budget denial with a validation or throttling
// status. Never classify a free-form message or expose the response body.
func liteLLMBudgetError(status int, body io.Reader) bool {
	switch status {
	case 400, 403, 422, 429:
	default:
		return false
	}
	const limit = 8 << 10
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	var result struct {
		Error struct {
			Type string
			Code json.RawMessage
		}
	}
	if err != nil || len(raw) > limit || !validEvent(raw) || json.Unmarshal(raw, &result) != nil {
		return false
	}
	var code string
	_ = json.Unmarshal(result.Error.Code, &code)
	for _, v := range []string{result.Error.Type, code} {
		switch v {
		case "budget_exceeded", "budget_exceeded_error", "BudgetExceededError":
			return true
		}
	}
	return false
}

func (p *gatewayProtocol) stream(r io.Reader, emit func(contract.Delta) error) (contract.Usage, error) {
	if p.policy.Kind == "ollama" {
		return streamOllama(r, p.model.ID, emit)
	}
	return streamCompatible(p.policy, r, emit)
}

// Discovery confirms membership only. A catalog must not expand the grant
// or override the verified per-deployment capabilities.
func (p *gatewayProtocol) models(r io.Reader) ([]ai.Model, error) {
	listed := compatibleModelListed
	if p.policy.Kind == "ollama" {
		listed = ollamaModelListed
	}
	ok, err := listed(r, p.model.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrModelUnavailable
	}
	return []ai.Model{copyModel(p.model)}, nil
}

func compatibleModelListed(r io.Reader, model string) (bool, error) {
	dec := jsontext.NewDecoder(r)
	if dec.PeekKind() != '{' {
		return false, errProvider
	}
	if _, err := dec.ReadToken(); err != nil {
		return false, errProvider
	}
	var data, found bool
	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil || name.String() == "error" {
			return false, errProvider
		}
		if name.String() != "data" {
			if dec.SkipValue() != nil {
				return false, errProvider
			}
			continue
		}
		data = true
		if dec.PeekKind() != '[' {
			return false, errProvider
		}
		if _, err := dec.ReadToken(); err != nil {
			return false, errProvider
		}
		for n := 0; dec.PeekKind() != ']'; n++ {
			if n >= 16384 {
				return false, errProvider
			}
			raw, err := dec.ReadValue()
			var entry struct {
				ID string `json:"id"`
			}
			if err != nil || !validEvent(raw) || json.Unmarshal(raw, &entry) != nil || entry.ID == "" {
				return false, errProvider
			}
			if entry.ID == model {
				if found {
					return false, errProvider
				}
				found = true
			}
		}
		if _, err := dec.ReadToken(); err != nil {
			return false, errProvider
		}
	}
	if _, err := dec.ReadToken(); err != nil || !data {
		return false, errProvider
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return false, errProvider
	}
	return found, nil
}
