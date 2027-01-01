package helm

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// A queued timeout must not consume capacity or start a deferred download.
// Rejected archives must also return their reservation to the shared budget.
func TestChartBudgetRecovery(t *testing.T) {
	allowLoopback(t)
	tgz := chartTgz(t, "web", "1.0.0")
	u := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/queued" {
			t.Error("canceled request reached the repository")
		}
		_, _ = w.Write(tgz)
	})
	const capacity = 2 * chartWorkBytes
	if !chartWork.TryAcquire(capacity) {
		t.Fatal("expected full initial capacity")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, _, err := FetchChart(ctx, u+"/queued", "web", "1.0.0", nil)
	chartWork.Release(capacity)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued fetch: %v", err)
	}

	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	if c, digest, err := FetchChart(ctx, u, "other", "1.0.0", nil); !errors.Is(err, errChartMismatch) || c != nil || digest != "" {
		t.Fatalf("mismatched chart returned usable content or unexpected error: %v", err)
	}
	if _, _, err := FetchChart(ctx, u, "web", "1.0.0", nil); err != nil {
		t.Fatalf("next fetch: %v", err)
	}
	if !chartWork.TryAcquire(capacity) {
		t.Fatal("chart budget was not fully restored")
	}
	chartWork.Release(capacity)
}
