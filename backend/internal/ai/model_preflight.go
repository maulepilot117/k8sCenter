package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// Only these fixed remedies may cross the provider boundary. Never include a
// transport error, provider response, credential or digest in a setup result.
var (
	ErrModelAuth     = errors.New("check the saved provider credential")
	ErrModelID       = errors.New("check the exact model ID and whether the model is available")
	ErrModelTrust    = errors.New("check the approved endpoint, TLS trust and provider binding")
	ErrModelMetadata = errors.New("check provider connectivity and model listing permissions")
)

// MetadataBinder supplies a single-use, GET-only transport and an owned
// credential buffer. The caller must clear the buffer after each page.
type MetadataBinder func(context.Context, string) (CloudBinding, error)

// LocalGateway is available only on a server-resolved private route. A
// credential proves neither private destination trust nor gateway tenancy.
func (r Route) LocalGateway() (GatewayPolicy, bool) {
	c := r.connection
	if r.TrustRef != "internal" || r.localDigest == ([32]byte{}) || r.localModel != r.Model ||
		c.ID != r.ID || c.Revision != r.Revision || c.OwnerID != r.OwnerID || c.Kind != r.Kind ||
		c.TrustRef != r.TrustRef || c.Endpoint != r.Origin+r.FixedPath {
		return GatewayPolicy{}, false
	}
	switch r.Kind {
	case "lm-studio", "ollama", "vllm":
	default:
		return GatewayPolicy{}, false
	}
	auth := "bearer"
	if r.localNoAuth {
		auth = "none"
	}
	return GatewayPolicy{RouteID: c.ID, Revision: c.Revision, Model: r.localModel, Kind: c.Kind,
		Endpoint: c.Endpoint, Auth: auth, LocalOnly: c.Kind == "ollama", CredentialSHA256: r.localDigest}, true
}

// CheckModel checks a saved selection without an inference, a paid probe or
// an export grant. The result is observational and grants no right to send.
// The same access and session must survive the handshake and the response.
func (s *Service) CheckModel(ctx context.Context, u *auth.User, a contract.ModelAccess) (contract.ModelSnapshot, error) {
	if s == nil || s.Router == nil {
		return contract.ModelSnapshot{}, contract.ErrDispatchUnavailable
	}
	store, ok := s.Router.Store.(interface {
		ModelForAccess(context.Context, contract.Scope) (contract.ModelSnapshot, error)
	})
	if !ok {
		return contract.ModelSnapshot{}, contract.ErrDispatchUnavailable
	}
	return s.checkModel(ctx, u, a, store.ModelForAccess)
}

// ValidChoiceModel rejects malformed public model names before an admin
// publishes them. The provider preflight still checks actual membership,
// credential binding and any narrower adapter-specific constraints.
func ValidChoiceModel(kind, model, billing string) bool {
	switch kind {
	case "bedrock":
		return billing == contract.SharedCredential && len(model) <= 192 && awsModel.MatchString(model)
	case "vertex-ai":
		return billing == contract.SharedCredential && cloudModel.MatchString(model)
	case "openai", "anthropic", "gemini", "azure-openai":
		return cloudModel.MatchString(model)
	case "litellm", "openrouter", "custom", "lm-studio", "vllm", "ollama":
		return len(model) <= 256 && gatewayModel.MatchString(model) && !strings.Contains(model, "//") && !strings.Contains(model, "/..") && !strings.HasSuffix(model, "/")
	}
	return false
}

// CheckDefaultModel verifies a proposed default without making it active.
// In particular a personal key must be checked as the payer, even before a
// first selection. The store repeats all eligibility checks on commit.
func (s *Service) CheckDefaultModel(ctx context.Context, u *auth.User, cluster string, d contract.ModelDefault) error {
	if s == nil || s.Router == nil || u == nil || s.Investigations == nil || s.Investigations.CheckProvider == nil {
		return contract.ErrDispatchUnavailable
	}
	store, ok := s.Router.Store.(interface {
		ModelCandidate(context.Context, string, string, contract.ModelDefault) (contract.ModelAccess, contract.ModelSnapshot, error)
	})
	if !ok {
		return contract.ErrDispatchUnavailable
	}
	a, _, err := store.ModelCandidate(ctx, u.ID, cluster, d)
	if err != nil {
		return dispatchError(err)
	}
	_, err = s.checkModel(ctx, u, a, func(ctx context.Context, _ contract.Scope) (contract.ModelSnapshot, error) {
		current, m, err := store.ModelCandidate(ctx, u.ID, cluster, d)
		if err != nil {
			return contract.ModelSnapshot{}, err
		}
		if !reflect.DeepEqual(current, a) {
			return contract.ModelSnapshot{}, contract.ErrConflict
		}
		return m, nil
	})
	return err
}

func (s *Service) checkModel(ctx context.Context, u *auth.User, a contract.ModelAccess, lookup func(context.Context, contract.Scope) (contract.ModelSnapshot, error)) (contract.ModelSnapshot, error) {
	var zero contract.ModelSnapshot
	if s == nil || u == nil || u.ID == "" || u.SessionID == "" || u.Scope != "" || s.Session == nil ||
		s.Router == nil || s.Investigations == nil || s.Investigations.CheckProvider == nil || !validUUID(a.ID) || a.Revision < 1 {
		return zero, contract.ErrDispatchDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	ctx, stop, err := s.Pause.Work(ctx)
	if err != nil {
		return zero, err
	}
	defer stop()
	q := contract.Scope{ActorID: u.ID, SessionID: u.SessionID, ClusterID: a.ClusterID,
		BindingID: a.BindingID, Generation: a.Generation, PolicyRev: a.PolicyRev, AccessID: a.ID,
		AccessRev: a.Revision, RouteID: a.RouteID, RouteRev: a.RouteRev, Model: a.Model}
	read := func(ctx context.Context) (contract.ModelSnapshot, error) {
		live, end, err := s.Session(ctx, q.ActorID, q.SessionID)
		if err != nil {
			return zero, dispatchError(err)
		}
		if live == nil || live.ID != q.ActorID || live.SessionID != q.SessionID || live.Scope != "" || !end.After(time.Now()) || ctx.Err() != nil {
			return zero, contract.ErrDispatchDenied
		}
		m, err := lookup(ctx, q)
		if err != nil {
			return zero, dispatchError(err)
		}
		if m.Model != q.Model || m.RouteID != q.RouteID || m.RouteRev != q.RouteRev {
			return zero, contract.ErrDispatchDenied
		}
		return m, nil
	}
	m, err := read(ctx)
	if err != nil {
		return zero, err
	}
	if m.Streaming != nil && !*m.Streaming || m.ContextLimit != nil && *m.ContextLimit < 2 {
		return zero, ErrModelID
	}
	c, err := s.Router.Store.Connection(ctx, q.ActorID, q.RouteID, q.RouteRev)
	if err != nil {
		return zero, dispatchError(err)
	}
	if c.ID != q.RouteID || c.Revision != q.RouteRev || c.Revoked || !c.HasCredential || !c.Shared && c.OwnerID != q.ActorID {
		return zero, contract.ErrDispatchDenied
	}
	if approved, err := s.Router.Prepare(c); err != nil || approved != c {
		return zero, ErrModelTrust
	}
	key, err := s.Router.Store.ConnectionCredential(ctx, q.ActorID, c)
	defer clear(key)
	if err != nil {
		return zero, dispatchError(err)
	}
	if len(key) == 0 || bytes.Contains([]byte(q.Model), key) {
		return zero, ErrModelAuth
	}
	if !c.Shared && (c.Kind == "bedrock" || c.Kind == "vertex-ai" || c.Kind == "azure-openai" && bytes.HasPrefix(key, []byte("entra:"))) {
		return zero, ErrModelTrust
	}
	endpoint, _ := url.Parse(c.Endpoint)
	r := Route{connection: c, ID: c.ID, OwnerID: c.OwnerID, Kind: c.Kind, Revision: c.Revision,
		Origin: endpoint.Scheme + "://" + endpoint.Host, FixedPath: endpoint.Path, TrustRef: c.TrustRef, Model: q.Model}
	if c.TrustRef == "internal" {
		r.localDigest = sha256.Sum256(key)
		r.localModel = q.Model
		r.localNoAuth = bytes.Equal(key, []byte("no-auth"))
	}
	check := func(ctx context.Context) error {
		fresh, err := read(ctx)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(m, fresh) {
			return contract.ErrDispatchDenied
		}
		if approved, err := s.Router.Prepare(c); err != nil || approved != c {
			return ErrModelTrust
		}
		return ctx.Err()
	}
	bind := func(ctx context.Context, target string) (CloudBinding, error) {
		b, err := s.Router.bindMetadata(ctx, q.ActorID, c, target, check)
		if err != nil || !bytes.Equal(key, b.Credential) {
			clear(b.Credential)
			return CloudBinding{}, ErrModelTrust
		}
		return b, nil
	}
	listed, err := s.Investigations.CheckProvider(ctx, r, key, bind)
	if err != nil {
		for _, safe := range []error{ErrModelAuth, ErrModelID, ErrModelTrust, ErrModelMetadata} {
			if errors.Is(err, safe) {
				return zero, safe
			}
		}
		return zero, ErrModelMetadata
	}
	if err := check(ctx); err != nil {
		return zero, err
	}
	if listed != nil {
		if listed.ID != m.Model || listed.PlanningLimit != 0 && listed.PlanningLimit < 2 {
			return zero, ErrModelID
		}
		if limit := listed.PlanningLimit; limit != 0 && (m.PlanningLimit == 0 || limit < m.PlanningLimit) {
			m.PlanningLimit = limit
		}
		if limit := listed.ContextLimit; limit != nil && (m.ContextLimit == nil || *limit < *m.ContextLimit) {
			if *limit < 2 {
				return zero, ErrModelID
			}
			m.ContextLimit = new(*limit)
		}
	}
	return m, nil
}
