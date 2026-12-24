package native

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"k8s.io/client-go/rest"
)

// A single collection shares a decompressed response budget across typed
// and dynamic clients, including retries, related reads and error bodies.
// Keep the router's impersonation, TLS and dial policy underneath it.
func collectionClient(cfg *rest.Config) (*http.Client, error) {
	base, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     &evidenceTransport{base: base, remaining: 1 << 20},
		Timeout:       cfg.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return contract.ErrDispatchDenied },
	}, nil
}

type evidenceTransport struct {
	base      http.RoundTripper
	mu        sync.Mutex
	remaining int64
}

func (t *evidenceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.remaining <= 0 {
		return nil, contract.ErrDispatchUnavailable
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// net/http normally removes gzip. Do not pass through opaque encodings.
	if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		t.remaining = 0
		return nil, contract.ErrDispatchUnavailable
	}
	limit := t.remaining + 1
	if resp.StatusCode == http.StatusOK && strings.HasSuffix(req.URL.Path, "/log") {
		if n, e := strconv.ParseInt(req.URL.Query().Get("limitBytes"), 10, 64); e == nil && n > 0 {
			// At this ceiling logSource always withholds the entire excerpt.
			limit = min(limit, n)
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil || int64(len(body)) > t.remaining {
		// Poison subsequent reads, including the final root recheck, even
		// when a graph treats an individual child failure as inconclusive.
		t.remaining = 0
		return nil, contract.ErrDispatchUnavailable
	}
	t.remaining -= int64(len(body))
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}
