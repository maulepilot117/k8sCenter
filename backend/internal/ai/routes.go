package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

type ConnectionStore interface {
	Connections(context.Context, string, bool) ([]contract.Connection, error)
	SaveConnection(context.Context, string, contract.Connection, []byte) (contract.Connection, error)
	RevokeConnection(context.Context, string, bool, string, int64) error
	Connection(context.Context, string, string, int64) (contract.Connection, error)
	ConnectionCredential(context.Context, string, contract.Connection) ([]byte, error)
}

type Router struct {
	Store        ConnectionStore
	Policies     PolicyStore
	Destinations *DestinationPolicy
	GatewayOnly  bool
	Gateways     map[string]bool // Exact installation-approved endpoints, including path.
}

// The ID and revision together reference the credential. A route never
// carries its cleartext or arbitrary request headers.
type Route struct {
	connection                         contract.Connection
	localDigest                        [32]byte
	localModel                         string
	localNoAuth                        bool
	ID, OwnerID, Kind                  string
	Revision                           int64
	Origin, FixedPath, TrustRef, Model string
}

// Nil capability values mean the adapter has no evidence either way.
type Model struct {
	ID                                               string
	Streaming, Tools, StructuredOutput, UsageSupport *bool
	ContextLimit                                     *int64
	PlanningLimit                                    int64 `json:"-"` // One-sided catalog restriction, never an observed context.
}

func (r *Router) Prepare(c contract.Connection) (contract.Connection, error) {
	endpoint, err := NormalizeEndpoint(c.Endpoint)
	if err != nil || r == nil || r.Destinations == nil {
		return contract.Connection{}, contract.ErrInvalidConnection
	}
	// Persist the private boundary even when TLS uses system roots. A
	// subsequent policy reload must never reinterpret a saved credential.
	if _, private := r.Destinations.Internal[endpoint]; private && c.TrustRef == "" {
		c.TrustRef = "internal"
	}
	if r.Destinations.Validate(endpoint, c.TrustRef) != nil {
		return contract.Connection{}, contract.ErrInvalidConnection
	}
	switch c.Kind {
	case "litellm", "openrouter":
		if r.GatewayOnly && !r.Gateways[endpoint] {
			return contract.Connection{}, contract.ErrInvalidConnection
		}
	case "openai", "anthropic", "gemini", "azure-openai", "bedrock", "vertex-ai", "ollama", "lm-studio", "vllm", "custom":
		if r.GatewayOnly {
			return contract.Connection{}, contract.ErrInvalidConnection
		}
	default:
		return contract.Connection{}, contract.ErrInvalidConnection
	}
	c.Endpoint = endpoint
	return c, nil
}

func permitsRoute(p contract.PolicySet, s contract.Scope) bool {
	if p.ClusterID != s.ClusterID || p.BindingID != s.BindingID || p.Generation != s.Generation || p.Revision != s.PolicyRev || !ValidPolicies(p) {
		return false
	}
	for _, g := range p.Grants {
		if g.RouteID != s.RouteID || g.RouteRev != s.RouteRev {
			continue
		}
		a, ok := selectAssignment(g, s.AssignmentID)
		if !ok || a.AgentID != s.AgentID || a.AgentRev != s.AgentRev || a.Model != s.Model ||
			!slices.ContainsFunc(g.Rules, func(rule contract.Policy) bool { return rule.Effect == "allow" }) {
			return false
		}
		d := Decide(s, slices.Concat(g.Rules, a.Rules))
		return d.Allowed && !s.ExpiresAt.After(d.Scope.ExpiresAt)
	}
	return false
}

// Resolve accepts a server-derived scope. It does not grant consent or
// perform DNS, credential decryption, or provider I/O.
func (r *Router) Resolve(ctx context.Context, s contract.Scope) (Route, error) {
	if r == nil || r.Policies == nil || r.Store == nil || !validUUID(s.RouteID) {
		return Route{}, contract.ErrConnectionNotFound
	}
	p, err := r.Policies.Policies(ctx, s.ClusterID)
	if err != nil {
		return Route{}, err
	}
	var access contract.ModelAccess
	if s.AccessID != "" {
		store, ok := r.Store.(interface {
			ModelAccess(context.Context, string, string, string) (contract.ModelAccess, error)
		})
		if !ok || !validScope(s, time.Now()) || !ValidPolicies(p) || len(p.Grants) != 0 ||
			p.ClusterID != s.ClusterID || p.BindingID != s.BindingID || p.Generation != s.Generation || p.Revision != s.PolicyRev {
			return Route{}, contract.ErrConnectionNotFound
		}
		access, err = store.ModelAccess(ctx, s.ActorID, s.ClusterID, s.AccessID)
		if err != nil {
			return Route{}, dispatchError(err)
		}
		if !access.MatchesRead(s) {
			return Route{}, contract.ErrConnectionNotFound
		}
	} else if !permitsRoute(p, s) {
		return Route{}, contract.ErrConnectionNotFound
	}
	c, err := r.Store.Connection(ctx, s.ActorID, s.RouteID, s.RouteRev)
	if err != nil {
		return Route{}, err
	}
	if c.ID != s.RouteID || c.Revision != s.RouteRev || c.Revoked || !c.HasCredential ||
		s.AccessID != "" && !readConnection(c, s.ActorID, access) ||
		(!c.Shared && (c.OwnerID != s.ActorID || !validUUID(c.TemplateID) || c.TemplateRev < 1)) {
		return Route{}, contract.ErrConnectionNotFound
	}
	approved, err := r.Prepare(c)
	if err != nil || approved != c {
		return Route{}, contract.ErrConnectionNotFound
	}
	u, _ := url.Parse(c.Endpoint)
	return Route{connection: c, ID: c.ID, Revision: c.Revision, OwnerID: c.OwnerID, Kind: c.Kind,
		Origin: u.Scheme + "://" + u.Host, FixedPath: u.Path, TrustRef: c.TrustRef, Model: s.Model}, nil
}

// pinReadCredential binds a trusted private endpoint to the selected model
// and credential revision. No credential survives preparation.
func (r Route) pinReadCredential(key []byte) (Route, bool) {
	if r.TrustRef == "internal" && (r.Kind == "lm-studio" || r.Kind == "ollama" || r.Kind == "vllm") {
		// Only the connection owner can opt into anonymous access on a
		// shared endpoint. A personal route must actually supply a token.
		r.localNoAuth = bytes.Equal(key, []byte("no-auth"))
		if r.localNoAuth && !r.connection.Shared {
			return Route{}, false
		}
		r.localDigest = sha256.Sum256(key)
		r.localModel = r.Model
	}
	return r, true
}

// bind is private to the backend. Future dispatch must call it per attempt
// after consent, RBAC and durable audit. Never cache its result. The caller
// must clear the credential immediately after applying provider-specific auth.
func (r *Router) bind(ctx context.Context, s contract.Scope) (http.RoundTripper, []byte, error) {
	return r.bindExpected(ctx, s, nil)
}

func (r *Router) bindExpected(ctx context.Context, s contract.Scope, expected *Route) (http.RoundTripper, []byte, error) {
	route, err := r.Resolve(ctx, s)
	if err != nil {
		return nil, nil, err
	}
	if expected != nil {
		want := *expected
		if s.AccessID != "" {
			// Compare the private credential pin after loading the key below.
			want.localDigest, want.localModel, want.localNoAuth = [32]byte{}, "", false
		}
		if want != route {
			return nil, nil, contract.ErrConnectionNotFound
		}
	}
	var model *ModelTimeouts
	if ctx.Value(modelRequestKey{}) == true {
		model = &r.Destinations.ModelTimeouts
	}
	tr, err := r.Destinations.newTransport(ctx, route.Origin+route.FixedPath, route.TrustRef, model)
	if err != nil {
		return nil, nil, err
	}
	// Recheck after potentially slow DNS. The final credential lookup also
	// enforces actor, revision, template and destination binding in storage.
	live, err := r.Resolve(ctx, s)
	if err != nil || live != route {
		return nil, nil, contract.ErrConnectionNotFound
	}
	key, err := r.Store.ConnectionCredential(ctx, s.ActorID, route.connection)
	valid := err == nil && len(key) > 0
	if valid && s.AccessID != "" {
		pinned, ok := route.pinReadCredential(key)
		valid = ok && expected != nil && *expected == pinned
	}
	if !valid {
		clear(key)
		return nil, nil, errors.New("AI credential unavailable")
	}
	return tr, key, nil
}
