//go:build linux && inventoryprofile

package k8s

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"
	rbac "k8s.io/api/rbac/v1"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/rest/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Point KUBEBUILDER_ASSETS at a matching envtest release, then run from backend:
// go test -tags inventoryprofile -run '^TestInventoryAPIServerCost$' -count=1 -timeout 10m -v ./internal/k8s
// This creates an isolated local control plane, never a caller's cluster.
// Set KUBECENTER_STREAM_FIRST=1 to reverse the order on a fresh control plane.
// Sampled RSS includes memory retained from seeding and earlier reads.
func TestInventoryAPIServerCost(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Fatal("set KUBEBUILDER_ASSETS to a trusted local envtest install")
	}
	const group = "inventory.example.test"
	type source struct {
		resource, kind, namespace string
		rows                      int
	}
	sources := []source{{"bgpnodes", "BgpNode", "", 5000}, {"ipamnodes", "IpamNode", "", 5000}, {"orders", "Order", "default", 10003}}
	env := &envtest.Environment{UseExistingCluster: new(bool)}
	for _, s := range sources {
		scope := ext.ClusterScoped
		if s.namespace != "" {
			scope = ext.NamespaceScoped
		}
		env.CRDs = append(env.CRDs, &ext.CustomResourceDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: s.resource + "." + group},
			Spec: ext.CustomResourceDefinitionSpec{
				Group: group, Names: ext.CustomResourceDefinitionNames{Plural: s.resource, Kind: s.kind}, Scope: scope,
				Versions: []ext.CustomResourceDefinitionVersion{{
					Name: "v1", Served: true, Storage: true,
					Schema: &ext.CustomResourceValidation{OpenAPIV3Schema: &ext.JSONSchemaProps{
						Type: "object", Properties: map[string]ext.JSONSchemaProps{"payload": {Type: "string"}},
					}},
				}},
			},
		})
	}
	// CRD installation can fail after both control-plane processes start.
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	server, err := inventoryAPIServerPID()
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	cfg.QPS = -1
	cfg.DisableCompression = true
	seed, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	payload := strings.Repeat("x", 4096)
	jobs, jobCtx := errgroup.WithContext(ctx)
	jobs.SetLimit(16)
	for _, s := range sources {
		res := seed.Resource(schema.GroupVersionResource{Group: group, Version: "v1", Resource: s.resource}).Namespace(s.namespace)
		for i := range s.rows {
			if jobCtx.Err() != nil {
				break
			}
			jobs.Go(func() error {
				obj := &unstructured.Unstructured{Object: map[string]any{"kind": s.kind, "apiVersion": group + "/v1", "metadata": map[string]any{"name": fmt.Sprintf("item-%05d", i)}, "payload": payload}}
				_, err := res.Create(jobCtx, obj, metav1.CreateOptions{})
				return err
			})
		}
	}
	if err := jobs.Wait(); err != nil {
		t.Fatal(err)
	}
	auth, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const user = "inventory-reader"
	role := &rbac.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: user}, Rules: []rbac.PolicyRule{{Verbs: []string{"list"}, APIGroups: []string{group}, Resources: []string{"bgpnodes", "ipamnodes", "orders"}}}}
	if _, err := auth.RbacV1().ClusterRoles().Create(ctx, role, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	binding := &rbac.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user}, Subjects: []rbac.Subject{{Kind: "User", Name: user}}, RoleRef: rbac.RoleRef{APIGroup: rbac.GroupName, Kind: "ClusterRole", Name: user}}
	if _, err := auth.RbacV1().ClusterRoleBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	read := rest.CopyConfig(cfg)
	read.Impersonate = rest.ImpersonationConfig{UserName: user}
	var calls, throttles atomic.Int32
	read.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return fake.CreateHTTPClient(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.Header.Get("Impersonate-User") != user {
				return nil, fmt.Errorf("expected a read as the fixture user")
			}
			calls.Add(1)
			resp, err := rt.RoundTrip(r)
			if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
				throttles.Add(1)
			}
			return resp, err
		}).Transport
	})
	buffered, err := dynamic.NewForConfig(read)
	if err != nil {
		t.Fatal(err)
	}
	streamed, err := newInventoryClient(read)
	if err != nil {
		t.Fatal(err)
	}
	// Wait for the API server's RBAC cache before starting the clock.
	probe := buffered.Resource(schema.GroupVersionResource{Group: group, Version: "v1", Resource: sources[0].resource})
	if err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, 5*time.Second, true, func(c context.Context) (bool, error) {
		_, err := probe.List(c, metav1.ListOptions{Limit: 1})
		if apierrors.IsForbidden(err) {
			return false, nil
		}
		return err == nil, err
	}); err != nil {
		t.Fatal(err)
	}
	type client struct {
		name string
		dyn  dynamic.Interface
	}
	a, b := client{"buffered", buffered}, client{"streamed", streamed}
	if os.Getenv("KUBECENTER_STREAM_FIRST") == "1" {
		a, b = b, a
	}
	expected := make([]string, len(sources))
	for i, c := range []client{a, b, b, a, a, b, b, a} {
		calls.Store(0)
		throttles.Store(0)
		runtime.GC()
		sample := func() (int64, int64) { return inventoryRSS(server), inventoryRSS(os.Getpid()) }
		srvStart, clientStart := sample()
		srvPeak, clientPeak := srvStart, clientStart
		var readers errgroup.Group
		hashes := make([]string, len(sources))
		stop := make(chan struct{})
		var sampleWG sync.WaitGroup
		sampleWG.Go(func() {
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tick.C:
					s, m := sample()
					srvPeak = max(srvPeak, s)
					clientPeak = max(clientPeak, m)
				}
			}
		})
		start := time.Now()
		for j, s := range sources {
			readers.Go(func() error {
				n := 0
				digest := sha256.New()
				gvr := schema.GroupVersionResource{Group: group, Version: "v1", Resource: s.resource}
				err := WalkControllerInventory(ctx, c.dyn, gvr, s.namespace, func(item *unstructured.Unstructured) {
					fmt.Fprintf(digest, "%s/%s/%s\n", item.GetNamespace(), item.GetName(), item.Object["payload"])
					n++
				})
				if err != nil {
					return err
				}
				if n != s.rows {
					return fmt.Errorf("%s: got %d rows, want %d", s.resource, n, s.rows)
				}
				hashes[j] = fmt.Sprintf("%x", digest.Sum(nil))
				return nil
			})
		}
		err := readers.Wait()
		elapsed := time.Since(start)
		close(stop)
		sampleWG.Wait()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			copy(expected, hashes)
		}
		for j, h := range hashes {
			if expected[j] != h {
				t.Fatalf("output mismatch for %s", sources[j].resource)
			}
		}
		if srvStart == 0 || clientStart == 0 {
			t.Fatal("cannot read process RSS")
		}
		t.Logf("run=%d mode=%s calls=%d 429s=%d elapsed_ms=%d server_start_KiB=%d server_peak_KiB=%d client_start_KiB=%d client_peak_KiB=%d", i, c.name, calls.Load(), throttles.Load(), elapsed.Milliseconds(), srvStart, srvPeak, clientStart, clientPeak)
	}
}

// Only inspect this test's own control-plane process.
func inventoryAPIServerPID() (int, error) {
	files, err := filepath.Glob("/proc/self/task/*/children")
	if err != nil {
		return 0, err
	}
	for _, file := range files {
		ids, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for _, id := range strings.Fields(string(ids)) {
			exe, err := os.Readlink("/proc/" + id + "/exe")
			if err == nil && filepath.Base(exe) == "kube-apiserver" {
				return strconv.Atoi(id)
			}
		}
	}
	return 0, fmt.Errorf("could not locate child kube-apiserver")
}

func inventoryRSS(pid int) int64 {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * int64(os.Getpagesize()) / 1024
}
