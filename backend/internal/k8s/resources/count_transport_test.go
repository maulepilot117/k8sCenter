package resources

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// Exercise real client-go decoding on loopback. The response byte counter
// excludes HTTP headers. All pages are synthetic and prepared before timing.
func BenchmarkPodCountTransport(b *testing.B) {
	var calls, bodyBytes atomic.Int64
	var pages [10][]byte
	for i := range pages {
		list := corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}}
		if i+1 < len(pages) {
			list.Continue = strconv.Itoa(i + 1)
		}
		for j := range 500 {
			list.Items = append(list.Items, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "demo", Name: fmt.Sprintf("pod-%04d", 500*i+j)}})
		}
		data, err := json.Marshal(list)
		if err != nil {
			b.Fatal(err)
		}
		pages[i] = data
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		page := 0
		var err error
		if token := q.Get("continue"); token != "" {
			page, err = strconv.Atoi(token)
		}
		if err != nil || page < 0 || page >= len(pages) || q.Get("limit") != "500" || r.URL.Path != "/api/v1/namespaces/demo/pods" || r.Header.Get("Impersonate-User") != "fixture" {
			http.Error(w, "invalid request", 400)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		n, _ := w.Write(pages[page])
		bodyBytes.Add(int64(n))
	}))
	defer server.Close()
	client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL, QPS: -1, Impersonate: rest.ImpersonationConfig{UserName: "fixture"}})
	if err != nil {
		b.Fatal(err)
	}
	h := &Handler{}
	for b.Loop() {
		n, cut, denied, err := h.countRemoteKind(b.Context(), client, "remote", podAdapter{}, countCheck{kind: "pods", ns: "demo"})
		if err != nil || n != 5000 || denied || cut {
			b.Fatalf("count=%d denied=%t cut=%t err=%v", n, denied, cut, err)
		}
	}
	server.CloseClientConnections()
	b.ReportMetric(float64(calls.Load())/float64(b.N), "requests/op")
	b.ReportMetric(float64(bodyBytes.Load())/float64(b.N), "body-B/op")
}
