package resources

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

func TestNativePageLimitAndEmptyResults(t *testing.T) {
	for _, tc := range []struct {
		limit string
		want  int64
	}{
		{"-1", 100},
		{"0", 100},
		{"1", 1},
		{"500", 500},
		{"2147483647", 500},
	} {
		t.Run(tc.limit, func(t *testing.T) {
			h, cs := remoteDashboardHandler(t, nil)
			var upstreamLimit int64
			cs.PrependReactor("list", "pods", func(a kt.Action) (bool, runtime.Object, error) {
				upstreamLimit = a.(kt.ListActionImpl).GetListOptions().Limit
				return true, &corev1.PodList{}, nil
			})
			q := url.Values{"paging": {"native-v1"}, "limit": {tc.limit}}
			rr := listResource(h, remoteTestClusterID, "pods", q, "ns")
			var page struct{ Data []objectMeta }
			if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &page) != nil || page.Data == nil || len(page.Data) != 0 {
				t.Fatalf("expected empty array, got %d %s", rr.Code, rr.Body)
			}
			if upstreamLimit != tc.want {
				t.Fatalf("upstream limit = %d, want %d", upstreamLimit, tc.want)
			}
		})
	}
}

func TestNativePodWalk(t *testing.T) {
	h, cs := remoteDashboardHandler(t, nil)
	h.ConfigureNativePaging("fixture-shared-secret")
	calls := 0
	revoked := false
	unauthenticated := false
	cs.PrependReactor("list", "pods", func(a kt.Action) (bool, runtime.Object, error) {
		calls++
		if unauthenticated {
			return true, nil, apierrors.NewUnauthorized("expired")
		}
		if revoked {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", fmt.Errorf("revoked"))
		}
		opts := a.(kt.ListActionImpl).GetListOptions()
		if opts.Limit != 1 {
			t.Errorf("limit %d", opts.Limit)
		}
		// Each new walk sees a shifted collection. The original opaque cursor
		// points to the immutable snapshot even under churn.
		pos := 0
		if opts.Continue == "" {
			pos = calls - 1
		} else if _, err := fmt.Sscanf(opts.Continue, "snapshot-%d", &pos); err != nil {
			t.Error(err)
		}
		next := ""
		if pos < 4 {
			next = fmt.Sprintf("snapshot-%d", pos+1)
		}
		return true, &corev1.PodList{ListMeta: metav1.ListMeta{Continue: next}, Items: []corev1.Pod{*runningPod("ns", fmt.Sprintf("p%d", 4-pos))}}, nil
	})
	q := url.Values{"paging": {"native-v1"}, "limit": {"1"}, "table": {"pod-v1"}}
	var first string
	for i := range 5 {
		rr := listResource(h, remoteTestClusterID, "pods", q, "ns")
		var page struct {
			Data     []objectMeta
			Metadata struct {
				Continue, Ordering string
				Total              *int
			}
		}
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &page) != nil || len(page.Data) != 1 || page.Data[0].Metadata.Name != fmt.Sprintf("p%d", 4-i) || page.Metadata.Ordering != "apiserver" || page.Metadata.Total != nil {
			t.Fatalf("page %d: %d %s", i, rr.Code, rr.Body)
		}
		if i == 0 {
			first = page.Metadata.Continue
			if first == "" || strings.Contains(first, "snapshot-") {
				t.Fatalf("bad token %q", first)
			}
			// Simulate a second replica with the same secret.
			h.ConfigureNativePaging("fixture-shared-secret")
		}
		q.Set("continue", page.Metadata.Continue)
	}
	if calls != 5 || q.Get("continue") != "" {
		t.Fatalf("calls=%d continue=%q", calls, q.Get("continue"))
	}
	q.Set("continue", first)
	for _, key := range []string{"phase", "labelSelector", "table", "limit", "paging", "continue"} {
		bad := url.Values{}
		for k, v := range q {
			bad[k] = v
		}
		bad.Set(key, map[string]string{"phase": "Pending", "labelSelector": "x=y", "table": "", "limit": "2", "paging": "", "continue": first + "x"}[key])
		if rr := listResource(h, remoteTestClusterID, "pods", bad, "ns"); rr.Code != http.StatusGone {
			t.Errorf("mismatched %s got %d", key, rr.Code)
		}
	}
	if rr := listResource(h, remoteTestClusterID, "pods", q, "other"); rr.Code != http.StatusGone {
		t.Error("namespace mismatch accepted")
	}
	if rr := listResource(h, "local", "pods", q, "ns"); rr.Code != http.StatusGone {
		t.Error("cluster mismatch accepted")
	}
	req := resourceRequest(remoteTestClusterID, "pods", q, "ns")
	user, _ := auth.UserFromContext(req.Context())
	user.KubernetesGroups = []string{"other"}
	rr := httptest.NewRecorder()
	h.HandleListResource(rr, req)
	if rr.Code != http.StatusGone || calls != 5 {
		t.Fatalf("changed identity accepted: %d calls=%d", rr.Code, calls)
	}
	revoked = true
	if rr := listResource(h, remoteTestClusterID, "pods", q, "ns"); rr.Code != http.StatusForbidden || calls != 6 {
		t.Fatalf("revoked: %d calls=%d", rr.Code, calls)
	}
	unauthenticated = true
	if rr := listResource(h, remoteTestClusterID, "pods", q, "ns"); rr.Code != http.StatusForbidden || calls != 7 {
		t.Fatalf("remote denial: %d calls=%d", rr.Code, calls)
	}
	h.AccessChecker.invalidateCluster(remoteTestClusterID)
	if rr := listResource(h, remoteTestClusterID, "pods", q, "ns"); rr.Code != http.StatusGone || calls != 7 {
		t.Error("token survived eviction")
	}
	expired := nativeCursor{Expires: time.Now().Add(-time.Second).Unix(), Continue: "test"}.token(h.pagingCipher, nil)
	if _, ok := readNativeCursor(h.pagingCipher, expired, nil); ok {
		t.Error("accepted expired token")
	}
}

func TestPodTableProjectionAndSeparateGet(t *testing.T) {
	for phase := range knownPodPhases {
		p := runningPod("ns", "p")
		p.UID = types.UID("uid")
		p.ResourceVersion = "42"
		p.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "controller", UID: "private-uid"}, {Name: "private-other"}}
		p.CreationTimestamp = metav1.Now()
		p.Annotations = map[string]string{"hidden": "private-data"}
		p.Spec.NodeName = "host"
		p.Spec.Containers = []corev1.Container{{Name: "private-name"}, {Name: "other"}}
		p.Status.Phase = phase
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "private-name", Ready: true, RestartCount: 3}, {Ready: false, RestartCount: 2}}
		h, _ := testHandler(t, p)
		query := url.Values{"table": {"pod-v1"}, "phase": {string(phase)}}
		rr := listResource(h, "local", "pods", query, "ns")
		var result struct{ Data []json.RawMessage }
		if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &result) != nil || len(result.Data) != 1 {
			t.Fatal(rr.Body)
		}
		watch, _ := json.Marshal(k8s.PodTableRow(p))
		if string(result.Data[0]) != string(watch) || strings.Contains(rr.Body.String(), "private-") {
			t.Fatal(rr.Body)
		}
		var row corev1.Pod
		if json.Unmarshal(result.Data[0], &row) != nil || row.Kind != "Pod" || len(row.OwnerReferences) != 1 || row.OwnerReferences[0].Kind != "ReplicaSet" || row.OwnerReferences[0].Name != "controller" || row.UID != p.UID || row.ResourceVersion != "42" || row.Name != p.Name || row.Namespace != p.Namespace || row.CreationTimestamp.Unix() != p.CreationTimestamp.Unix() || row.Status.Phase != phase || row.Spec.NodeName != "host" || len(row.Spec.Containers) != 2 || len(row.Status.ContainerStatuses) != 2 || !row.Status.ContainerStatuses[0].Ready || row.Status.ContainerStatuses[1].RestartCount != 2 {
			t.Fatalf("%s: %s", phase, rr.Body)
		}
		if full := listResource(h, "local", "pods", nil, "ns"); !strings.Contains(full.Body.String(), "private-data") {
			t.Fatal("cache modified")
		}
		h.AccessChecker = NewAlwaysDenyAccessChecker()
		if detail := getResource(h, "local", "pods", "ns", "p"); detail.Code != http.StatusForbidden || strings.Contains(detail.Body.String(), "private-data") {
			t.Fatalf("detail: %s", detail.Body)
		}
	}
}

func TestDeleteCarriesSnapshotUID(t *testing.T) {
	for _, query := range []string{"uid=", "uid=old&uid=new", "uid=%zz"} {
		if _, ok := deletionOptions(httptest.NewRequest("DELETE", "/?"+query, nil)); ok {
			t.Fatal("accepted malformed precondition", query)
		}
	}
	for _, kind := range []string{"pods", "jobs", "namespaces"} {
		cs := fake.NewSimpleClientset()
		cs.PrependReactor("delete", kind, func(a kt.Action) (bool, runtime.Object, error) {
			opts := a.(kt.DeleteAction).GetDeleteOptions()
			if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != "original" {
				t.Fatal("snapshot UID lost", kind)
			}
			if kind == "jobs" && (opts.PropagationPolicy == nil || *opts.PropagationPolicy != metav1.DeletePropagationBackground) {
				t.Fatal("lost job propagation policy")
			}
			return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), "db-0", fmt.Errorf("replaced"))
		})
		opts, ok := deletionOptions(httptest.NewRequest("DELETE", "/?uid=original", nil))
		if !ok || !apierrors.IsConflict(GetAdapter(kind).Delete(t.Context(), cs, "ns", "db-0", opts)) {
			t.Fatal("did not preserve conflict", kind)
		}
	}
}
