package worker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

const workerID = "4820d543-fd45-41a5-95b0-daeb8f96c1dc"

type unavailableClient struct {
	Client
	calls int
}

func (c *unavailableClient) Claim(context.Context, string) (*contract.WorkerGrant, error) {
	c.calls++
	if c.calls <= 3 {
		return nil, errors.New("sensitive response")
	}
	return nil, nil
}

func TestWorkerClaimErrors(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	defer slog.SetDefault(old)
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
		defer cancel()
		if err := Run(ctx, &unavailableClient{}, "shared"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
	logs := buf.String()
	if strings.Count(logs, "level=WARN") != 1 || strings.Count(logs, "level=INFO") != 1 ||
		strings.Contains(logs, "sensitive") || strings.Count(logs, "\n") != 2 {
		t.Fatalf("expected only a sanitized outage and recovery message, got %q", logs)
	}
}

func testGrant() contract.WorkerGrant {
	return contract.WorkerGrant{Pool: "shared", Token: "first", Lease: contract.Lease{
		JobID: "fae4d957-5314-49f8-8907-1d706f6fd530", WorkerID: workerID, Epoch: 1, ExpiresAt: time.Now().Add(contract.LeaseDuration),
	}}
}

type scriptedClient struct {
	t                                  *testing.T
	claims, renewals, events, finishes int
	dispatches                         int
	delay                              time.Duration
	failure                            string
}

func (c *scriptedClient) Claim(ctx context.Context, pool string) (*contract.WorkerGrant, error) {
	c.claims++
	if pool != "shared" {
		c.t.Error("wrong pool")
	}
	if c.claims > 1 || c.failure == "empty" {
		return nil, nil
	}
	g := testGrant()
	if c.failure == "expiry" {
		g.Lease.ExpiresAt = time.Now().Add(time.Second)
	}
	return &g, nil
}

func (c *scriptedClient) Renew(ctx context.Context, g contract.WorkerGrant) (*contract.WorkerGrant, error) {
	c.renewals++
	if c.failure == "renew" || c.failure == "dispatch-revoked" {
		return nil, contract.ErrLeaseLost
	}
	if c.failure == "stall" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	g.Token = "renewed"
	g.Lease.ExpiresAt = time.Now().Add(contract.LeaseDuration)
	return &g, nil
}

func (c *scriptedClient) Next(ctx context.Context, g contract.WorkerGrant) (string, error) {
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(c.delay):
	}
	if c.failure == "unexpected" {
		return "unapproved", nil
	}
	if strings.HasPrefix(c.failure, "dispatch") {
		return "dispatch", nil
	}
	return "wait", nil
}

func (c *scriptedClient) Dispatch(ctx context.Context, g contract.WorkerGrant) error {
	c.dispatches++
	if c.failure == "dispatch-lost" {
		return errors.New("response lost")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(31 * time.Second):
		return nil
	}
}

func (c *scriptedClient) Event(ctx context.Context, g contract.WorkerGrant, e contract.Event) (int64, error) {
	c.events++
	if e.JobID != g.Lease.JobID || e.Kind != "progress" || len(e.Payload) != 0 || len(e.EvidenceIDs) != 0 {
		c.t.Error("invalid progress event")
	}
	if (c.delay > contract.HeartbeatInterval || c.dispatches > 0) && g.Token != "renewed" {
		c.t.Error("event used old grant")
	}
	if c.failure == "event" {
		return 0, errors.New("response lost")
	}
	return 1, nil
}

func (c *scriptedClient) Finish(ctx context.Context, g contract.WorkerGrant, status string) error {
	c.finishes++
	if status != "waiting" {
		c.t.Errorf("status %q", status)
	}
	if c.failure == "finish" {
		return errors.New("response lost")
	}
	return nil
}

func TestWorkerRun(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		delay                      time.Duration
		renewals, events, finishes int
	}{
		{"wait", 0, 0, 1, 1},
		{"dispatch", 0, 3, 1, 1},
		{"dispatch-lost", 0, 0, 0, 0},
		{"dispatch-revoked", 0, 1, 0, 0},
		{"heartbeat", 31 * time.Second, 3, 1, 1},
		{"renew", 12 * time.Second, 1, 0, 0},
		{"expiry", 2 * time.Second, 0, 0, 0},
		{"stall", 22 * time.Second, 1, 0, 0},
		{"unexpected", 0, 0, 0, 0},
		{"event", 0, 0, 1, 0},
		{"finish", 0, 0, 1, 1},
		{"empty", 0, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &scriptedClient{t: t, delay: tc.delay, failure: tc.name}
				ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
				defer cancel()
				if err := Run(ctx, client, "shared"); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Run: %v", err)
				}
				want := 0
				if strings.HasPrefix(tc.name, "dispatch") {
					want = 1
				}
				if client.dispatches != want {
					t.Fatalf("dispatches=%d, want %d", client.dispatches, want)
				}
				if client.claims < 2 || client.claims > 36 || client.renewals != tc.renewals || client.events != tc.events || client.finishes != tc.finishes {
					t.Fatalf("calls: claims=%d renewals=%d events=%d finishes=%d", client.claims, client.renewals, client.events, client.finishes)
				}
			})
		})
	}
}
