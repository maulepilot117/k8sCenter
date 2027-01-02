package k8s

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
)

// One cancellation domain per remote credential. Eviction retires clients
// already held by handlers as well as those in the router's caches.
type credentialLifetime struct {
	ctx    context.Context
	cancel context.CancelFunc
}

func (cr *ClusterRouter) credentialContext(id string, revision uint64) (context.Context, error) {
	cr.revisionMu.Lock()
	defer cr.revisionMu.Unlock()
	if revision != cr.revisions[id] {
		return nil, errors.New("cluster credential changed")
	}
	if cr.lifetimes == nil {
		cr.lifetimes = make(map[string]credentialLifetime)
	}
	life, ok := cr.lifetimes[id]
	if !ok {
		life.ctx, life.cancel = context.WithCancel(context.Background())
		cr.lifetimes[id] = life
	}
	return life.ctx, nil
}

type credentialTransport struct {
	ctx  context.Context
	next http.RoundTripper
}

func bindCredential(ctx context.Context) func(http.RoundTripper) http.RoundTripper {
	return func(next http.RoundTripper) http.RoundTripper {
		return credentialTransport{ctx, next}
	}
}

func (t credentialTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.ctx.Err() != nil {
		return nil, context.Canceled
	}
	// SPDY uses a bidirectional response body, and is closed at the socket below.
	if r.Header.Get("Upgrade") != "" {
		return t.next.RoundTrip(r)
	}
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(t.ctx, cancel)
	release := func() { stop(); cancel() }
	resp, err := t.next.RoundTrip(r.WithContext(ctx))
	if err != nil || resp.Body == nil {
		release()
		return resp, err
	}
	resp.Body = &credentialBody{resp.Body, release}
	return resp, nil
}

type credentialBody struct {
	io.ReadCloser
	release func()
}

func (b *credentialBody) Close() error {
	b.release()
	return b.ReadCloser.Close()
}

type credentialConn struct {
	net.Conn
	stop func() bool
}

func (c *credentialConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (t *StreamTransport) dialStream(ctx context.Context, network, address string) (net.Conn, error) {
	if t.lifetime == nil {
		return t.dial(ctx, network, address)
	}
	if t.lifetime.Err() != nil {
		return nil, context.Canceled
	}
	conn, err := t.dial(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if t.lifetime.Err() != nil {
		_ = conn.Close()
		return nil, context.Canceled
	}
	return &credentialConn{conn, context.AfterFunc(t.lifetime, func() { _ = conn.Close() })}, nil
}
