package k8s

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

// An API server that refuses the WebSocket upgrade must get an SPDY attempt
// next, so exec keeps working on clusters and proxies without WebSocket.
func TestNewLocalExecExecutor_FallsBackToSPDY(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		http.Error(w, "no upgrade", http.StatusBadRequest)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL + "/api/v1/namespaces/ns/pods/p/exec?command=sh&stdout=true")
	ex, err := NewLocalExecExecutor(&rest.Config{Host: srv.URL}, u)
	if err != nil {
		t.Fatalf("NewLocalExecExecutor: %v", err)
	}
	if err := ex.StreamWithContext(context.Background(), remotecommand.StreamOptions{Stdout: io.Discard}); err == nil {
		t.Fatal("expected an error from a server that refuses every upgrade")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(methods) != 2 || methods[0] != http.MethodGet || methods[1] != http.MethodPost {
		t.Fatalf("requests = %v, want [GET POST] (WebSocket, then SPDY)", methods)
	}
}
