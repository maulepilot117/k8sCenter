package k8s

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
)

type responseBudgetKey struct{}

// ResponseBudget limits the response bytes returned to client-go across
// a group of GETs. It belongs to the caller, never to a cached client.
type ResponseBudget struct{ remaining atomic.Int64 }

func NewResponseBudget(bytes int64) *ResponseBudget {
	b := &ResponseBudget{}
	b.remaining.Store(bytes)
	return b
}

func (b *ResponseBudget) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, responseBudgetKey{}, b)
}

func (b *ResponseBudget) Exceeded() bool { return b.remaining.Load() < 0 }

var errResponseBudget = errors.New("remote response budget exceeded")

type budgetTransport struct{ base http.RoundTripper }

func (t budgetTransport) WrappedRoundTripper() http.RoundTripper { return t.base }

func (t budgetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	budget, _ := req.Context().Value(responseBudgetKey{}).(*ResponseBudget)
	if budget == nil || req.Method != http.MethodGet {
		return t.base.RoundTrip(req)
	}
	if budget.Exceeded() {
		return nil, errResponseBudget
	}
	res, err := t.base.RoundTrip(req)
	if err != nil || res == nil || res.Body == nil {
		return res, err
	}
	if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusUnauthorized {
		// Preserve the actual refusal even if its body alone exceeds the budget.
		// Never let a later-page refusal become a partial success.
		res.Body.Close()
		res.Body = http.NoBody
		res.ContentLength = 0
		return res, nil
	}
	res.Body = &budgetBody{ReadCloser: res.Body, budget: budget}
	return res, nil
}

type budgetBody struct {
	io.ReadCloser
	budget *ResponseBudget
}

func (b *budgetBody) Read(p []byte) (int, error) {
	left := b.budget.remaining.Load()
	if left < 0 {
		return 0, errResponseBudget
	}
	// One extra byte distinguishes exact EOF from overflow. Limit the
	// simultaneous in-flight reads even when io.ReadAll grows its buffer.
	n, err := b.ReadCloser.Read(p[:min(int64(len(p)), 32<<10, left+1)])
	if b.budget.remaining.Add(-int64(n)) < 0 {
		return 0, errResponseBudget
	}
	return n, err
}
