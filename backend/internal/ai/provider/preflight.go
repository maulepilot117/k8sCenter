package provider

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

// ValidateBinding checks protocol and identity requirements without constructing
// an inference attempt. The caller must independently authorize the route.
func ValidateBinding(d Dependencies) error {
	r := d.Route
	if d.GatewayBinder != nil {
		if d.Binder != nil || d.Identity != (ai.CloudIdentity{}) || r.Kind == "ollama" && !localOllamaModel(r.Model) {
			return errRejected
		}
		_, err := ai.GatewayEndpoint(r, d.Gateway, false)
		return err
	}
	if d.Binder == nil || d.Gateway != (ai.GatewayPolicy{}) {
		return errRejected
	}
	_, _, err := ai.CloudEndpoints(r, d.Identity)
	return err
}

// CheckMetadata verifies exact membership without a generation or identity
// exchange. Return a catalog match when listed, never a planning default.
func CheckMetadata(ctx context.Context, d Dependencies, bind ai.MetadataBinder) (*ai.Model, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ValidateBinding(d) != nil {
		return nil, ErrModelUnavailable
	}
	r := d.Route
	switch r.Kind {
	case "ollama", "lm-studio", "vllm":
		if r.TrustRef != "internal" {
			// Public deployments require an exact installation approval.
			// Only approved private destinations support automatic discovery.
			if r.TrustRef == "" && d.Gateway.Manual {
				return nil, nil
			}
			return nil, errRejected
		}
		if bind == nil {
			return nil, errRejected
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		// Keep installation pins immutable. Only the discovery copy can GET.
		d.Gateway.Manual = false
		p := gatewayProtocol{binder: metadataGateway(bind), policy: d.Gateway, model: ai.Model{ID: r.Model}}
		response, err := p.open(ctx, r, nil)
		if err == ErrDiscoveryUnsupported {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		defer response.Close()
		in := &boundedResponse{reader: io.LimitedReader{R: response, N: maxResponseBytes}}
		_, err = p.models(in)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if in.failed {
			return nil, errProvider
		}
		return nil, err
	default:
		list, err := catalog(ctx, r.Kind, r.Model, bind)
		if err == ErrDiscoveryUnsupported {
			return nil, ctx.Err()
		}
		if err != nil {
			return nil, err
		}
		// Gateways and identity-bound clouds expose only the pinned deployment.
		if list.Manual {
			return nil, nil
		}
		for _, m := range list.Models {
			if m.ID == r.Model {
				return &m, nil
			}
		}
		if list.Partial {
			return nil, errProvider
		}
		return nil, ErrModelUnavailable
	}
}

// Adapt only model discovery to the authorization-bound GET transport.
// gatewayProtocol.open retains its credential digest check and wipes the key.
type metadataGateway ai.MetadataBinder

func (bind metadataGateway) BindGateway(ctx context.Context, _ contract.Scope, r ai.Route, p ai.GatewayPolicy, discovery bool) (http.RoundTripper, []byte, error) {
	target, err := ai.GatewayEndpoint(r, p, true)
	if err != nil || !discovery {
		return nil, nil, errRejected
	}
	b, err := bind(ctx, target)
	if b.Identity != nil {
		err = errRejected
	}
	return b.Provider, b.Credential, err
}
