package ai

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// GatewayPolicy is an immutable, administrator-approved snapshot. Tenant is
// the account the pinned credential belongs to, never a client-supplied header.
// Upstream is a single OpenRouter provider. LiteLLM grants use a virtual key
// issued for the exact tenant and model alias by the gateway administrator.
type GatewayPolicy struct {
	RouteID, Kind, Endpoint, Model, Tenant, Upstream, Auth string
	// Optional exact response identifiers when the service returns a
	// canonical model ID or display name instead of the request slug.
	ResponseModel, ResponseProvider string
	Revision                        int64
	CredentialSHA256                [sha256.Size]byte
	LocalOnly, Manual               bool
}

// ApprovedGateway is the trusted binding supplied by the backend. The caller
// must replace the connection revision to change any approval field.
type ApprovedGateway struct {
	Router *Router
	Policy GatewayPolicy
}

var gatewayName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
var gatewayDisplayName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _./()-]{0,127}$`)
var gatewayModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,190}(:[A-Za-z0-9_.-]+)?$`)

// GatewayEndpoint only appends fixed operations to the exact approved base.
// No model identifiers are interpolated into a path.
func GatewayEndpoint(r Route, p GatewayPolicy, discovery bool) (string, error) {
	invalid := contract.ErrInvalidConnection
	base, err := NormalizeEndpoint(p.Endpoint)
	if err != nil || base != p.Endpoint || base != r.Origin+r.FixedPath || p.Kind != r.Kind || p.RouteID != r.ID || r.ID == "" || r.Revision < 1 ||
		p.Revision != r.Revision || p.Model != r.Model || len(p.Model) > 256 || !gatewayModel.MatchString(p.Model) ||
		strings.Contains(p.Model, "//") || strings.Contains(p.Model, "/..") || strings.HasSuffix(p.Model, "/") ||
		p.CredentialSHA256 == ([32]byte{}) || p.LocalOnly != (r.Kind == "ollama") || discovery && p.Manual {
		return "", invalid
	}
	if (p.Tenant != "" && r.Kind != "openrouter" && r.Kind != "litellm") || (p.Upstream != "" && r.Kind != "openrouter") {
		return "", invalid
	}
	if p.ResponseModel != "" && (r.Kind == "ollama" || len(p.ResponseModel) > 256 || !gatewayModel.MatchString(p.ResponseModel)) ||
		p.ResponseProvider != "" && (r.Kind != "openrouter" || !gatewayDisplayName.MatchString(p.ResponseProvider) || strings.TrimSpace(p.ResponseProvider) != p.ResponseProvider) {
		return "", invalid
	}
	if p.Auth == "none" && r.TrustRef != "internal" {
		return "", invalid
	}
	switch r.Kind {
	case "ollama":
		if r.TrustRef != "internal" || p.Auth != "none" && p.Auth != "bearer" {
			return "", invalid
		}
		if discovery {
			return base + "/api/tags", nil
		}
		return base + "/api/chat", nil
	case "lm-studio", "vllm":
		if p.Auth != "bearer" && p.Auth != "none" {
			return "", invalid
		}
	case "custom":
		if p.Auth != "bearer" && p.Auth != "none" && p.Auth != "x-api-key" {
			return "", invalid
		}
	case "litellm":
		if p.Auth != "virtual" || !gatewayName.MatchString(p.Tenant) {
			return "", invalid
		}
	case "openrouter":
		// Exclude routing shortcuts and aliases that can choose a different model.
		vendor, model, ok := strings.Cut(p.Model, "/")
		if base != "https://openrouter.ai/api/v1" || r.TrustRef != "" || p.Auth != "bearer" || !gatewayName.MatchString(p.Tenant) ||
			!gatewayName.MatchString(p.Upstream) || !ok || !gatewayName.MatchString(vendor) || !gatewayName.MatchString(model) ||
			strings.EqualFold(vendor, "openrouter") {
			return "", invalid
		}
	default:
		return "", invalid
	}
	if discovery {
		return base + "/models", nil
	}
	return base + "/chat/completions", nil
}

// BindGateway reuses the router's live policy and credential checks, including
// gateway-only mode, template revocation, DNS revalidation and TLS pinning.
func (a *ApprovedGateway) BindGateway(ctx context.Context, s contract.Scope, r Route, p GatewayPolicy, discovery bool) (http.RoundTripper, []byte, error) {
	if a == nil || a.Router == nil || a.Policy != p {
		return nil, nil, contract.ErrInvalidConnection
	}
	target, err := GatewayEndpoint(r, p, discovery)
	if err != nil {
		return nil, nil, err
	}
	u, err := url.Parse(target)
	if err != nil {
		return nil, nil, contract.ErrInvalidConnection
	}
	tr, key, err := a.Router.bindExpected(ctx, s, &r)
	if err != nil {
		return nil, nil, err
	}
	if sha256.Sum256(key) != p.CredentialSHA256 {
		clear(key)
		return nil, nil, contract.ErrConnectionNotFound
	}
	bound := tr.(*boundTransport)
	bound.endpoint = *u
	bound.method = http.MethodPost
	if discovery {
		bound.method = http.MethodGet
	}
	return bound, key, nil
}
