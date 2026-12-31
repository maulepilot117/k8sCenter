package networking

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

type rotatingConfigClient struct {
	*fakeNetClients
	replacement *fake.Clientset
	calls       int
}

func (c *rotatingConfigClient) ClientForCluster(ctx context.Context, id, name string, groups []string) (kubernetes.Interface, error) {
	c.calls++
	if c.calls > 1 {
		return c.replacement, nil
	}
	return c.fakeNetClients.ClientForCluster(ctx, id, name, groups)
}

func TestRemoteConfigProbeIsRequestAndClientScoped(t *testing.T) {
	get := func(h *Handler) string {
		t.Helper()
		w := httptest.NewRecorder()
		h.HandleCNIConfig(w, networkingRequest("GET", "/api/v1/networking/cni/config", netRemoteCluster))
		var result struct{ Data CiliumConfig }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal(w.Code, w.Body)
		}
		return result.Data.Config["ipam"]
	}
	update := func(c *fake.Clientset) {
		t.Helper()
		maps := c.CoreV1().ConfigMaps("kube-system")
		cm, err := maps.Get(t.Context(), ciliumConfigMapName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cm.Data["ipam"] = "changed"
		if _, err = maps.Update(t.Context(), cm, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	original := remoteCiliumCluster()
	h, _ := remoteConfigHandler(original)
	if got := get(h); got != "multi-pool" {
		t.Fatal(got)
	}
	reads := 0
	for _, a := range original.Actions() {
		if a.Matches("get", "configmaps") {
			reads++
		}
	}
	if reads != 1 {
		t.Fatalf("cold config reads = %d, want one", reads)
	}
	update(original)
	if got := get(h); got != "changed" {
		t.Fatalf("cached config %q", got)
	}
	h, _ = remoteConfigHandler(remoteCiliumCluster())
	h.Clients = &rotatingConfigClient{fakeNetClients: h.Clients.(*fakeNetClients), replacement: original}
	if got := get(h); got != "changed" {
		t.Fatalf("reused another client's config %q", got)
	}
}
