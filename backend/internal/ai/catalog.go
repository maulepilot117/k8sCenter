package ai

import (
	"context"
	"net/http"
	"net/url"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// BindCatalog creates one GET-only transport. The provider supplies the exact
// page query. Neither a saved private address nor a gateway can be used as a
// direct cloud catalog. An administrator need not have a grant to list models.
func (r *Router) BindCatalog(ctx context.Context, actor string, c contract.Connection, endpoint string, authorize func(context.Context) error) (CloudBinding, error) {
	if !c.Shared || c.TrustRef != "" {
		return CloudBinding{}, contract.ErrDispatchDenied
	}
	switch c.Kind {
	case "openai", "anthropic", "gemini":
		return r.bindMetadata(ctx, actor, c, endpoint, authorize)
	}
	return CloudBinding{}, contract.ErrInvalidConnection
}

// bindMetadata allows only model-list GETs. Private connections require
// server-side model access checks in addition to the installed trust policy.
func (r *Router) bindMetadata(ctx context.Context, actor string, c contract.Connection, endpoint string, authorize func(context.Context) error) (CloudBinding, error) {
	var zero CloudBinding
	if r == nil || r.Store == nil || r.GatewayOnly || authorize == nil || actor == "" || !validUUID(c.ID) || (!c.Shared && c.OwnerID != actor) || !c.HasCredential || c.Revoked || c.Revision < 1 {
		return zero, contract.ErrDispatchDenied
	}
	if approved, err := r.Prepare(c); err != nil || approved != c {
		return zero, contract.ErrInvalidConnection
	}
	target, err := url.Parse(endpoint)
	if err != nil {
		return zero, contract.ErrInvalidConnection
	}
	switch c.Kind {
	case "openai", "anthropic", "gemini":
		path := "/v1/models"
		if c.Kind == "gemini" {
			path = "/v1beta/models"
		}
		// Reuse the exact public root allowlist from inference.
		_, _, err = CloudEndpoints(Route{ID: c.ID, Revision: c.Revision, Kind: c.Kind, Origin: c.Endpoint, Model: "catalog", TrustRef: c.TrustRef}, CloudIdentity{})
		if err != nil || target.User != nil || target.Fragment != "" || target.RawPath != "" || target.Scheme+"://"+target.Host != c.Endpoint || target.Path != path {
			return zero, contract.ErrInvalidConnection
		}
	case "lm-studio", "ollama", "vllm":
		path := "/models"
		if c.Kind == "ollama" {
			path = "/api/tags"
		}
		if c.TrustRef != "internal" || endpoint != c.Endpoint+path {
			return zero, contract.ErrInvalidConnection
		}
	default:
		return zero, contract.ErrInvalidConnection
	}
	tr, err := r.Destinations.transport(ctx, c.Endpoint, c.TrustRef)
	if err != nil {
		return zero, err
	}
	check := func(ctx context.Context) error {
		if err := authorize(ctx); err != nil {
			return err
		}
		if live, err := r.Store.Connection(ctx, actor, c.ID, c.Revision); err != nil || live != c {
			return contract.ErrConnectionNotFound
		}
		return ctx.Err()
	}
	if err = check(ctx); err != nil {
		return zero, err
	}
	b := tr.(*boundTransport)
	b.method, b.cloudKind, b.endpoint = http.MethodGet, c.Kind, *target
	// Recheck after the second DNS lookup and TLS handshake, before any
	// credential bytes leave the process.
	if err = BindTransferCheck(context.WithValue(ctx, transferCheckKey{}, check), b); err != nil {
		return zero, err
	}
	key, err := r.Store.ConnectionCredential(ctx, actor, c)
	if err != nil || len(key) == 0 {
		clear(key)
		return zero, contract.ErrConnectionNotFound
	}
	return CloudBinding{Provider: b, Credential: key}, nil
}
