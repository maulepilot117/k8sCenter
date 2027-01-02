package server

import (
	"context"
	"fmt"
	"github.com/kubecenter/kubecenter/internal/access"
	"k8s.io/client-go/rest"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestManagedDiscoveryRemoteLatency(t *testing.T) {
	if testing.Short() {
		t.Skip("remote round trip simulation")
	}
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(60 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"apiVersion":"authorization.k8s.io/v1","kind":"SelfSubjectAccessReview","status":{"allowed":true}}`)
	}))
	defer target.Close()
	var user access.WorkloadIdentity
	for i := range 64 {
		user.Sources = append(user.Sources, access.Source{Namespace: fmt.Sprintf("ns-%d", i), Role: "kc-editor"})
	}
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	row := targetInfo{}
	probeGrants(ctx, &rest.Config{Host: target.URL}, user, &row)
	if row.Status != "ready" || len(row.Grants) != 64 || calls.Load() != 1024 {
		t.Fatalf("status=%s grants=%d requests=%d", row.Status, len(row.Grants), calls.Load())
	}
}
