package helm

import (
	"context"
	"errors"
	"fmt"
	"github.com/kubecenter/kubecenter/internal/auth"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type visibilityProbe struct {
	calls atomic.Int32
	fail  string
}

func (p *visibilityProbe) CanAccess(ctx context.Context, cluster, user string, groups []string, verb, resource, ns string) (bool, error) {
	p.calls.Add(1)
	if verb != "list" || resource != "secrets" || user != "test" {
		return false, errors.New("wrong scope")
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(4 * time.Millisecond):
	}
	if ns == p.fail {
		return false, errors.New("unavailable")
	}
	return ns != "b", nil
}
func TestVisibilityOrderAndFailure(t *testing.T) {
	for _, fail := range []string{"", "c"} {
		p := &visibilityProbe{fail: fail}
		ns := []string{"d", "b", "c", "a", "d", "e", "f", "g"}
		start := time.Now()
		got, admin, err := NewVisibility(p).SecretNamespaces(t.Context(), &auth.User{KubernetesUsername: "test"}, ns)
		t.Logf("K101 fail=%q %d us %d checks", fail, time.Since(start).Microseconds(), p.calls.Load())
		if admin || fail == "" && (err != nil || !slices.Equal(got, []string{"d", "c", "a", "d", "e", "f", "g"}) || p.calls.Load() != 8) || fail != "" && (err == nil || got != nil) {
			t.Fatalf("visibility %v %t %v", got, admin, err)
		}
	}
}
func TestSparseReleaseReads(t *testing.T) {
	a := new(secretAPI)
	for i := range 16 {
		a.secrets = append(a.secrets, apiSecret(t, "ns", fmt.Sprintf("web-%d", i), 1, "1", "1.0.0"))
	}
	var mu sync.Mutex
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("fieldSelector") != "" {
			calls.Add(1)
			time.Sleep(5 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		a.ServeHTTP(w, r)
	}))
	defer srv.Close()
	cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(nil, slog.Default(), nil, nil, nil)
	run := func() {
		t.Helper()
		out, err := h.listReleases(t.Context(), cs.CoreV1(), "local", "ns")
		if err != nil || len(out) != 16 {
			t.Fatalf("releases %d: %v", len(out), err)
		}
	}
	run()
	for misses := 1; misses <= 8; misses++ {
		mu.Lock()
		for i := range misses {
			a.secrets[i].ResourceVersion = fmt.Sprint(1 + misses)
		}
		mu.Unlock()
		calls.Store(0)
		start := time.Now()
		run()
		t.Logf("K100 misses=%d %d us calls=%d", misses, time.Since(start).Microseconds(), calls.Load())
		if int(calls.Load()) != misses {
			t.Fatal("unexpected list count")
		}
	}
}
