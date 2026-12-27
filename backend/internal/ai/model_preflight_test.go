package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type preflightFixture struct {
	routeFixture
	scope   contract.Scope
	revoked atomic.Bool
}

func (f *preflightFixture) ModelForAccess(_ context.Context, q contract.Scope) (contract.ModelSnapshot, error) {
	if f.revoked.Load() || q.ActorID != f.scope.ActorID || q.AccessID != f.scope.AccessID || q.AccessRev != f.scope.AccessRev || q.ClusterID != f.scope.ClusterID || q.BindingID != f.scope.BindingID || q.Generation != f.scope.Generation || q.RouteID != f.row.ID || q.RouteRev != f.row.Revision || q.Model != f.scope.Model || q.PolicyRev != f.scope.PolicyRev {
		return contract.ModelSnapshot{}, contract.ErrDispatchDenied
	}
	return contract.ModelSnapshot{RouteID: q.RouteID, RouteRev: q.RouteRev, Model: q.Model}, nil
}

func TestModelPreflightPinnedGET(t *testing.T) {
	const endpoint = "https://example.com/v1"
	const model = "meta/muse-glimmer-1.5"
	var requests, status atomic.Int32
	status.Store(200)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "GET" || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("unexpected metadata request")
		}
		w.Header().Set("Location", "https://example.com/other")
		w.WriteHeader(int(status.Load()))
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	ip := netip.MustParseAddr("10.33.3.2")
	internal := InternalService{Addresses: []netip.Addr{ip}, Roots: roots}
	p := &DestinationPolicy{Internal: map[string]InternalService{endpoint: internal}, lookup: func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{ip}, nil },
		dial: func(ctx context.Context, n, a string) (net.Conn, error) {
			if a != "10.33.3.2:443" {
				t.Error("unapproved dial")
			}
			return (&net.Dialer{}).DialContext(ctx, n, server.Listener.Addr().String())
		}}
	u := &auth.User{ID: "reader", SessionID: "session"}
	c := contract.Connection{Shared: true, OwnerID: "owner", Kind: "lm-studio", ID: uuid.NewString(), Revision: 2, HasCredential: true, Endpoint: endpoint, TrustRef: "internal"}
	a := contract.ModelAccess{ID: uuid.NewString(), Revision: 1, ClusterID: "local", BindingID: uuid.NewString(), Generation: "gen", PolicyRev: 1, RouteID: c.ID, RouteRev: c.Revision, Model: model}
	f := &preflightFixture{routeFixture: routeFixture{row: c}, scope: contract.Scope{ActorID: u.ID, ClusterID: a.ClusterID, BindingID: a.BindingID, Generation: a.Generation, PolicyRev: a.PolicyRev, AccessID: a.ID, AccessRev: a.Revision, Model: model}}
	svc := &Service{Router: &Router{Store: f, Destinations: p}, Session: func(context.Context, string, string) (*auth.User, time.Time, error) {
		return u, time.Now().Add(time.Minute), nil
	}, Investigations: &Investigations{}}
	target := endpoint + "/models"
	svc.Investigations.CheckProvider = func(ctx context.Context, r Route, key []byte, bind MetadataBinder) (*Model, error) {
		pin, ok := r.LocalGateway()
		if !ok || pin.CredentialSHA256 != sha256.Sum256(key) || pin.Model != model || pin.Endpoint != endpoint || pin.Revision != 2 || pin.Auth != "bearer" {
			t.Fatal("incorrect local binding")
		}
		for _, change := range []func(*Route){
			func(v *Route) { v.Model = "other" }, func(v *Route) { v.Revision++ },
			func(v *Route) { v.OwnerID = "different" }, func(v *Route) { v.FixedPath = "/other" },
			func(v *Route) { v.Kind = "vllm" }, func(v *Route) { v.TrustRef = "" },
		} {
			changed := r
			change(&changed)
			if _, ok := changed.LocalGateway(); ok {
				t.Fatal("transferred a credential pin to a modified route")
			}
		}
		b, err := bind(ctx, target)
		if err != nil {
			return nil, err
		}
		defer clear(b.Credential)
		req, _ := http.NewRequestWithContext(ctx, "GET", target, nil)
		req.Header.Set("Authorization", "Bearer "+string(b.Credential))
		res, err := b.Provider.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		res.Body.Close()
		return nil, nil
	}
	success, err := svc.CheckModel(t.Context(), u, a)
	if err != nil || success.Model != model || success.Streaming != nil || success.ContextLimit != nil || requests.Load() != 1 {
		t.Fatalf("preflight: %+v %v", success, err)
	}
	encoded, _ := json.Marshal(success)
	if bytes.Contains(encoded, []byte("test")) || bytes.Contains(encoded, []byte("credential")) {
		t.Fatal("exposed key material")
	}
	deny := func(want int32) {
		t.Helper()
		m, err := svc.CheckModel(t.Context(), u, a)
		if err == nil || m != (contract.ModelSnapshot{}) || requests.Load() != want || bytes.Contains([]byte(err.Error()), []byte("test")) {
			t.Fatalf("failed open or leaked: %v (%d requests)", err, requests.Load())
		}
	}
	target = endpoint + "/chat/completions"
	deny(1)
	target = endpoint + "/models"
	status.Store(307)
	deny(2)
	status.Store(200)
	p.Internal[endpoint] = InternalService{Addresses: internal.Addresses, Roots: x509.NewCertPool()}
	deny(2)
	delete(p.Internal, endpoint)
	deny(2)
	p.Internal[endpoint] = internal
	svc.Router.GatewayOnly = true
	deny(2)
	svc.Router.GatewayOnly = false
	f.row.Revision++
	deny(2)
	f.row = c
	a.Model = "other"
	deny(2)
	a.Model = model
	original := p.dial
	p.dial = func(ctx context.Context, n, a string) (net.Conn, error) {
		f.revoked.Store(true)
		return original(ctx, n, a)
	}
	deny(2)
	f.revoked.Store(false)
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return nil, time.Time{}, errors.New("test")
	}
	deny(2)
}
