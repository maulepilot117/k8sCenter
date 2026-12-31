package helm

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestChartBudgetWaitCanceled(t *testing.T) {
	allowLoopback(t)
	if !chartWork.TryAcquire(2 * chartWorkBytes) {
		t.Fatal("leaked chart reservation")
	}
	defer chartWork.Release(2 * chartWorkBytes)
	u := serve(t, func(http.ResponseWriter, *http.Request) { t.Error("started download before admission") })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := FetchChart(ctx, u, "web", "1.0.0", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("chart budget cancellation: %v", err)
	}
}
