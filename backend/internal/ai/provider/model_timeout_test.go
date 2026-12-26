package provider

import (
	"context"
	"testing"
	"time"
)

func TestInvestigationDeadline(t *testing.T) {
	d, q := gatewayFixture("ollama", &cloudRecorder{})
	d.Timeout = 20 * time.Minute
	d.Decision.Scope.ExpiresAt = time.Now().Add(15 * time.Minute)
	q.Scope = d.Decision.Scope
	p, err := PrepareTransfer(d, q, "investigation")
	if err != nil {
		t.Fatal(err)
	}
	a := p.(*preparedTransfer).adapter
	for _, limit := range []time.Duration{10 * time.Minute, 30 * time.Minute} {
		end := time.Now().Add(limit)
		parent, stop := context.WithDeadline(t.Context(), end)
		defer stop()
		ctx, cancel, err := a.start(parent, d.Route)
		if err != nil {
			t.Fatal(err)
		}
		defer cancel()
		want := end
		if d.Decision.Scope.ExpiresAt.Before(want) {
			want = d.Decision.Scope.ExpiresAt
		}
		if got, ok := ctx.Deadline(); !ok || !got.Equal(want) {
			t.Fatalf("got deadline %v, want %v", got, want)
		}
	}
}
