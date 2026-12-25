package ai

import (
	"context"
	"net/http"
)

// SafeMCPIdentifier applies the same credential screening as other AI exports.
// The registry separately restricts each identifier to its protocol grammar.
func SafeMCPIdentifier(s string) bool { return safeFieldName(s) }

func (p *DestinationPolicy) mcpTrust(endpoint string) string {
	if p != nil {
		if _, ok := p.Internal[endpoint]; ok {
			return "internal"
		}
	}
	return ""
}

// ValidateMCP checks an offline review against this installation's policy.
// Trust comes only from an exact match in the installation's service map.
func (p *DestinationPolicy) ValidateMCP(endpoint string) error {
	return p.Validate(endpoint, p.mcpTrust(endpoint))
}

// PostMCP creates a fresh DNS-pinned connection for one request. The final
// gate runs on that verified TLS connection before any HTTP bytes are sent.
func (p *DestinationPolicy) PostMCP(req *http.Request, gate func(context.Context) error) (*http.Response, error) {
	if gate == nil || req.URL == nil || req.Method != http.MethodPost {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errDestination
	}
	endpoint := req.URL.String()
	ctx := context.WithValue(req.Context(), transferCheckKey{}, gate)
	tr, err := p.transport(ctx, endpoint, p.mcpTrust(endpoint))
	if err != nil || BindTransferCheck(ctx, tr) != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errDestination
	}
	bound := tr.(*boundTransport)
	bound.mcp = true
	bound.method = http.MethodPost
	return bound.RoundTrip(req.WithContext(ctx))
}
