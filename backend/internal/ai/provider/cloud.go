package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"mime"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// CloudBinder is implemented by *ai.Router. It supplies freshly bound,
// single-use transports and an owned credential buffer for one attempt.
type CloudBinder interface {
	BindCloud(context.Context, contract.Scope, ai.Route, ai.CloudIdentity) (ai.CloudBinding, error)
}

var _ CloudBinder = (*ai.Router)(nil)

type Dependencies struct {
	Binder        CloudBinder
	GatewayBinder GatewayBinder
	Gateway       ai.GatewayPolicy
	Override      *ai.Model
	Route         ai.Route
	Identity      ai.CloudIdentity
	Model         ai.Model
	Decision      contract.Decision
	Maximum       contract.Usage
	Timeout       time.Duration
}

type cloudProtocol struct {
	beforeSend          func(context.Context, http.RoundTripper, []byte) error
	kind                string
	binder              CloudBinder
	identity            ai.CloudIdentity
	scope               contract.Scope
	endpoint, authority string
	used                atomic.Bool
	marshal             func(wireRequest) ([]byte, error)
	decode              func(io.Reader, func(contract.Delta) error) (contract.Usage, error)
}

// New creates one attempt. Only the explicitly provisioned model is visible.
// The caller still needs consent, current policy, audit and a budget reservation.
func New(kind string, deps Dependencies) (Adapter, error) {
	r, s := deps.Route, deps.Decision.Scope
	if kind != r.Kind || deps.Timeout <= 0 || !deps.Decision.Allowed ||
		!contract.ValidBudgetScope(s, time.Now()) || r.ID != s.RouteID || r.Revision != s.RouteRev ||
		r.Model != s.Model || r.Model != deps.Model.ID || !deps.Maximum.ValidMaximum() {
		return nil, errRejected
	}
	switch kind {
	case "ollama", "lm-studio", "vllm", "openrouter", "litellm", "custom":
		return newGateway(deps)
	}
	endpoint, authority, err := ai.CloudEndpoints(r, deps.Identity)
	if err != nil || deps.Binder == nil || deps.GatewayBinder != nil || deps.Gateway != (ai.GatewayPolicy{}) || deps.Override != nil {
		return nil, errRejected
	}
	p := &cloudProtocol{kind: kind, binder: deps.Binder, identity: deps.Identity, endpoint: endpoint, authority: authority}
	switch kind {
	case "openai", "azure-openai":
		p.marshal, p.decode = encodeOpenAI, streamOpenAI
	case "gemini", "vertex-ai":
		p.marshal, p.decode = encodeGemini, streamGemini
	case "anthropic":
		p.marshal, p.decode = encodeAnthropic, streamAnthropic
	case "bedrock":
		p.marshal, p.decode = encodeBedrock, streamBedrock
	default:
		return nil, errRejected
	}
	a := newBoundedAdapter(p, r, deps.Model, deps.Decision, deps.Maximum)
	a.timeout = deps.Timeout
	p.scope = a.decision.Scope
	return &configuredAdapter{a, copyModel(deps.Model)}, nil
}

type configuredAdapter struct {
	*boundedAdapter
	model ai.Model
}

func copyModel(m ai.Model) ai.Model {
	if m.Tools != nil {
		m.Tools = new(*m.Tools)
	}
	if m.StructuredOutput != nil {
		m.StructuredOutput = new(*m.StructuredOutput)
	}
	if m.Streaming != nil {
		m.Streaming = new(*m.Streaming)
	}
	if m.UsageSupport != nil {
		m.UsageSupport = new(*m.UsageSupport)
	}
	if m.ContextLimit != nil {
		m.ContextLimit = new(*m.ContextLimit)
	}
	return m
}

func (a *configuredAdapter) Models(ctx context.Context, r ai.Route) ([]ai.Model, error) {
	_, cancel, err := a.start(ctx, r)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return []ai.Model{copyModel(a.model)}, nil
}

func (p *cloudProtocol) models(io.Reader) ([]ai.Model, error) { return nil, errRejected }
func (p *cloudProtocol) encode(q wireRequest) ([]byte, error) {
	names := make(map[string]bool)
	for _, tool := range q.Tools {
		if names[tool.Name] || !jsonObject(tool.Schema) {
			return nil, errRejected
		}
		names[tool.Name] = true
	}
	return p.marshal(q)
}

func (p *cloudProtocol) stream(r io.Reader, emit func(contract.Delta) error) (contract.Usage, error) {
	return p.decode(r, emit)
}

func (p *cloudProtocol) open(ctx context.Context, r ai.Route, body []byte) (io.ReadCloser, error) {
	if len(body) == 0 || p.used.Swap(true) {
		return nil, errRejected
	}
	b, err := p.binder.BindCloud(ctx, p.scope, r, p.identity)
	defer clear(b.Credential)
	if err != nil || b.Provider == nil || len(b.Credential) == 0 {
		return nil, ErrAuthentication
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errRejected
	}
	req.Header.Set("Content-Type", "application/json")
	accept := "text/event-stream"
	if r.Kind == "bedrock" {
		accept = "application/vnd.amazon.eventstream"
	}
	req.Header.Set("Accept", accept)
	if err := p.authorize(req, body, b); err != nil {
		return nil, providerError(err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// RoundTrip directly. Redirects, alternate hosts and retries are forbidden.
	if p.beforeSend != nil {
		if err := p.beforeSend(ctx, b.Provider, body); err != nil {
			return nil, err
		}
	}
	res, err := b.Provider.RoundTrip(req)
	if res == nil || res.Body == nil {
		return nil, errProvider
	}
	media, _, parseErr := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err == nil && res.StatusCode == http.StatusOK && parseErr == nil && media == accept && res.Header.Get("Content-Encoding") == "" {
		return res.Body, nil
	}
	res.Body.Close()
	switch res.StatusCode {
	case 401, 403:
		return nil, ErrAuthentication
	case 404:
		return nil, ErrModelUnavailable
	case 429:
		return nil, ErrRateLimited
	default:
		return nil, errProvider
	}
}

func (p *cloudProtocol) authorize(req *http.Request, body []byte, b ai.CloudBinding) error {
	var client *http.Client
	if p.authority != "" {
		if b.Identity == nil {
			return ErrAuthentication
		}
		// Identity exchanges retain the short attempt bound even when
		// generation can continue for the remainder of a longer run.
		identityCtx, cancel := context.WithTimeout(req.Context(), maxDuration)
		defer cancel()
		client = &http.Client{Transport: &identityTransport{ctx: identityCtx, endpoint: p.authority, transport: b.Identity},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	var key string
	var err error
	switch p.kind {
	case "azure-openai":
		// The stored credential carries its mode. A lost Entra binding
		// must never cause the client secret to become an API key.
		if client == nil {
			raw, ok := bytes.CutPrefix(b.Credential, []byte("api-key:"))
			if !ok {
				return ErrAuthentication
			}
			key = string(raw)
		} else {
			secret, ok := bytes.CutPrefix(b.Credential, []byte("entra:"))
			if !ok {
				return ErrAuthentication
			}
			key, err = azureToken(req.Context(), p.identity, secret, client)
		}
	case "vertex-ai":
		// Connection credentials are single-line strings. Decode only PEM
		// data, never a service account document containing a token URL.
		pemKey, decodeErr := base64.StdEncoding.Strict().AppendDecode(nil, b.Credential)
		defer clear(pemKey)
		if decodeErr != nil {
			return ErrAuthentication
		}
		key, err = vertexToken(req.Context(), p.identity, pemKey, client)
	case "bedrock":
		return signBedrock(req, body, b.Credential, p.identity, client)
	default:
		key = string(b.Credential)
	}
	if err == ErrRateLimited {
		return err
	}
	if err != nil || key == "" {
		return ErrAuthentication
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 33 || key[i] > 126 {
			return ErrAuthentication
		}
	}
	switch p.kind {
	case "anthropic":
		req.Header.Set("X-Api-Key", key)
		req.Header.Set("Anthropic-Version", "2023-06-01")
	case "gemini":
		req.Header.Set("X-Goog-Api-Key", key)
	case "openai", "vertex-ai":
		req.Header.Set("Authorization", "Bearer "+key)
	case "azure-openai":
		if client == nil {
			req.Header.Set("Api-Key", key)
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	default:
		return ErrAuthentication
	}
	return nil
}

// Identity libraries only receive a client for the exact configured issuer.
// Some token sources use background requests, so restore the attempt deadline.
type identityTransport struct {
	ctx       context.Context
	endpoint  string
	transport http.RoundTripper
	used      atomic.Bool
}

func (t *identityTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.used.Swap(true) || t.ctx.Err() != nil || req.Method != http.MethodPost || req.URL.String() != t.endpoint ||
		(req.Host != "" && req.Host != req.URL.Host) {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, ErrAuthentication
	}
	res, err := t.transport.RoundTrip(req.WithContext(t.ctx))
	if res == nil || res.Body == nil {
		return nil, ErrAuthentication
	}
	defer res.Body.Close()
	if err != nil || res.StatusCode < 200 || (res.StatusCode >= 300 && res.StatusCode < 400) || res.Header.Get("Content-Encoding") != "" {
		return nil, ErrAuthentication
	}
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(raw) > limit {
		return nil, ErrAuthentication
	}
	res.Body = io.NopCloser(bytes.NewReader(raw))
	return res, nil
}
