package provider

import (
	"context"
	"crypto/sha256"
	"net/http"
	"slices"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type preparedTransfer struct {
	size    int64
	adapter *boundedAdapter
	request contract.Request
	digest  [32]byte
}

// PrepareTransfer runs the selected protocol's encoder without opening a
// connection. Only backend configuration supplies the binders and model.
func PrepareTransfer(d Dependencies, q contract.Request, purpose string) (ai.PreparedTransfer, error) {
	a, err := New(d.Route.Kind, d)
	if err != nil {
		return nil, err
	}
	base := a.(interface{ probeAdapter() *boundedAdapter }).probeAdapter()
	switch purpose {
	case "probe":
		if !ai.ValidProbeRequest(q) || base.model.Streaming != nil && !*base.model.Streaming {
			return nil, errRejected
		}
		base.synthetic = true
		// A listed model can have a trusted ceiling before its first
		// streaming observation. Apply it only to this fixed prompt.
		base.contextTokens = base.max.Tokens()
		if base.model.ContextLimit != nil {
			base.contextTokens = *base.model.ContextLimit
		}
	case "investigation":
		base.investigation = true
		if q.Scope.AccessID != "" || q.Scope.AccessRev != 0 {
			// Leave the observed model and optional capability gates intact.
			base.contextTokens = base.model.InvestigationContext(q.Scope)
			if base.max.Tokens() > base.contextTokens || q.MaxOutputTokens > base.contextTokens/2 {
				return nil, errRejected
			}
		}
	default:
		return nil, errRejected
	}
	body, err := base.encode(q)
	if err != nil {
		return nil, err
	}
	// Capture a bounded private copy so changes to the source cannot affect
	// provider bytes, citations or tool proposal validation.
	q.Scope = base.decision.Scope
	q.Messages = slices.Clone(q.Messages)
	q.EvidenceIDs = slices.Clone(q.EvidenceIDs)
	q.Tools = slices.Clone(q.Tools)
	for i := range q.Tools {
		q.Tools[i].Schema = slices.Clone(q.Tools[i].Schema)
	}
	q.ResponseSchema = slices.Clone(q.ResponseSchema)
	p := &preparedTransfer{adapter: base, request: q, digest: sha256.Sum256(body), size: int64(len(body))}
	switch tr := base.protocol.(type) {
	case *cloudProtocol:
		tr.beforeSend = p.beforeSend
	case *gatewayProtocol:
		tr.beforeSend = p.beforeSend
	default:
		return nil, errRejected
	}
	return p, nil
}

func (p *preparedTransfer) Digest() [32]byte { return p.digest }
func (p *preparedTransfer) Size() int64      { return p.size }

// Recheck after DNS, credential lookup and any cloud authentication.
func (p *preparedTransfer) beforeSend(ctx context.Context, tr http.RoundTripper, body []byte) error {
	if sha256.Sum256(body) != p.digest {
		return contract.ErrConsentRequired
	}
	return ai.BindTransferCheck(ctx, tr)
}

func (p *preparedTransfer) Stream(ctx context.Context, emit func(contract.Delta) error) (contract.Usage, error) {
	return p.adapter.Stream(ctx, p.adapter.route, p.request, emit)
}
