package k8s

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

type syntheticBody struct {
	bytes  atomic.Int64
	status int
}
type countingResponse struct {
	io.ReadCloser
	n *atomic.Int64
}

func (c countingResponse) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.n.Add(int64(n))
	return n, err
}
func (b *syntheticBody) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{Header: http.Header{"Content-Type": {"application/json"}}, StatusCode: b.status, Body: countingResponse{io.NopCloser(strings.NewReader(strings.Repeat("x", 1<<20))), &b.bytes}}, nil
}

func TestBudgetBeforeDecodeAndReusableClient(t *testing.T) {
	base := &syntheticBody{status: 200}
	transport := budgetTransport{base: base}
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: "https://mock.invalid", Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	b := NewResponseBudget(2048)
	_, err = cs.CoreV1().Pods("").List(b.Context(t.Context()), metav1.ListOptions{})
	if err == nil || !b.Exceeded() || base.bytes.Load() != 2049 {
		t.Fatalf("budget failure: %v read %d", err, base.bytes.Load())
	}
	base.status = 403
	_, err = cs.CoreV1().Pods("").List(NewResponseBudget(1).Context(t.Context()), metav1.ListOptions{})
	if !apierrors.IsForbidden(err) || base.bytes.Load() != 2049 {
		t.Fatalf("refusal lost: %v after %d bytes", err, base.bytes.Load())
	}
	base.status = 200
	for _, method := range []string{"GET", "POST"} {
		req, err := http.NewRequest(method, "https://mock.invalid", nil)
		if err != nil {
			t.Fatal(err)
		}
		if method == "POST" {
			req = req.WithContext(b.Context(t.Context()))
		}
		res, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if err != nil || n != 1<<20 {
			t.Fatal(method, n, err)
		}
	}
}

type blockedRegistration struct {
	calls            atomic.Int32
	record           *store.ClusterRecord
	started, release chan struct{}
}

func (s *blockedRegistration) Get(ctx context.Context, id string) (*store.ClusterRecord, error) {
	if s.calls.Add(1) == 1 {
		close(s.started)
		select {
		case <-s.release:
			return s.record, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("registration missing")
}

func TestRegistrationEvictionFencesClientBuild(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	source := &blockedRegistration{record: testClusterRecord(t, time.Now()), started: make(chan struct{}), release: make(chan struct{})}
	router := newRemoteTestRouter(nil)
	router.clusterStore = source
	client := func() error { _, err := router.ClientForCluster(ctx, "remote-1", "alice", nil); return err }
	done := make(chan error, 1)
	go func() { done <- client() }()
	select {
	case <-source.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	router.EvictCluster("remote-1")
	if err := client(); err == nil || !strings.Contains(err.Error(), "registration missing") {
		t.Fatalf("joined old config lookup: %v", err)
	}
	close(source.release)
	if err := <-done; err == nil {
		t.Fatal("pre-eviction client returned")
	}
	if err := client(); err == nil || source.calls.Load() != 3 {
		t.Fatalf("stale cache: err=%v calls=%d", err, source.calls.Load())
	}
}
