package k8s

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// SingleWriteClients constructs an isolated impersonating client. Shared
// discovery, dry runs and ordinary cluster clients keep their retry policies.
type SingleWriteClients struct{ ClusterClients }

type writeKey struct{}

// WithSingleWrite permits exactly one live request, including across client-go
// retries. Allocate a fresh context only after authorizing the next object.
func WithSingleWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, writeKey{}, new(atomic.Bool))
}

func (c SingleWriteClients) DynamicClientForCluster(ctx context.Context, id, user string, groups []string) (dynamic.Interface, error) {
	router, ok := c.ClusterClients.(interface {
		RESTConfigForCluster(context.Context, string, string, []string) (*rest.Config, error)
	})
	if !ok || id == "" || user == "" {
		return nil, errors.New("missing execution router or identity")
	}
	cfg, err := router.RESTConfigForCluster(ctx, id, user, groups)
	if err != nil {
		return nil, err
	}
	if cfg == nil || cfg.Impersonate.UserName != user || !slices.Equal(cfg.Impersonate.Groups, groups) {
		return nil, errors.New("execution identity mismatch")
	}
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, err
	}
	// HTTPClientFor may return a shared client. Never change it in place.
	isolated := *client
	isolated.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	isolated.Transport = singleWriteTransport{client.Transport}
	return dynamic.NewForConfigAndClient(cfg, &isolated)
}

type singleWriteTransport struct{ base http.RoundTripper }

func (t singleWriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet || r.URL.Query().Get("dryRun") == "All" {
		return t.base.RoundTrip(r)
	}
	used, _ := r.Context().Value(writeKey{}).(*atomic.Bool)
	if used == nil || !used.CompareAndSwap(false, true) {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, errors.New("unapproved or repeated write")
	}
	req := r.Clone(r.Context())
	req.GetBody = nil
	res, err := t.base.RoundTrip(req)
	if res != nil {
		res.Header.Del("Retry-After")
	}
	return res, err
}
