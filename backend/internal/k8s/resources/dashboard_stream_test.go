package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
)

type dashboardWire func(*http.Request) (*http.Response, error)

func (d dashboardWire) RoundTrip(req *http.Request) (*http.Response, error) { return d(req) }

func dashboardEncode(t testing.TB, obj runtime.Object, media string) []byte {
	t.Helper()
	var body bytes.Buffer
	var err error
	if media == runtime.ContentTypeProtobuf {
		err = protobuf.NewSerializer(scheme.Scheme, scheme.Scheme).Encode(obj, &body)
	} else {
		err = json.NewEncoder(&body).Encode(obj)
	}
	if err != nil {
		t.Fatal(err)
	}
	return body.Bytes()
}

func dashboardHTTP(t testing.TB, wire dashboardWire) (*Handler, *kubernetes.Clientset) {
	t.Helper()
	config := &rest.Config{Host: "https://cluster.invalid", Transport: wire, QPS: -1, Impersonate: rest.ImpersonationConfig{UserName: "alice", Groups: []string{"engineering"}}}
	cs, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	return &Handler{Logger: slog.Default(), AccessChecker: NewAlwaysAllowAccessChecker(), remoteClient: func(context.Context, string, *auth.User) (kubernetes.Interface, error) { return cs, nil }}, cs
}

func dashboardResponse(media string, body []byte, code int) *http.Response {
	return &http.Response{Header: http.Header{"Content-Type": {media}}, StatusCode: code, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: -1}
}

func dashboardCall(h *Handler) (DashboardSummary, error) {
	req := requestWithUser("GET", "/api/v1/cluster/dashboard-summary?coverage=1", "")
	req = req.WithContext(middleware.WithClusterID(req.Context(), remoteTestClusterID))
	w := httptest.NewRecorder()
	h.HandleDashboardSummary(w, req)
	var result struct{ Data DashboardSummary }
	if w.Code != 200 {
		return result.Data, fmt.Errorf("status %d", w.Code)
	}
	err := json.Unmarshal(w.Body.Bytes(), &result)
	return result.Data, err
}

// Pre-encode the input outside the benchmark. The timed path goes through
// client-go on both builds, including content negotiation and health scoring.
func BenchmarkDashboardTransport(b *testing.B) {
	for _, media := range []string{runtime.ContentTypeJSON, runtime.ContentTypeProtobuf} {
		for _, width := range []int{0, 16384} {
			b.Run(fmt.Sprintf("%s/%d", media, width), func(b *testing.B) {
				pods := &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}}
				claims := &corev1.PersistentVolumeClaimList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaimList"}}
				for i := range 500 {
					m := metav1.ObjectMeta{Name: fmt.Sprint(i)}
					if width > 0 {
						m.Annotations = map[string]string{"payload": strings.Repeat("x", width-i%1024)}
					}
					pods.Items = append(pods.Items, corev1.Pod{ObjectMeta: m, Status: corev1.PodStatus{Phase: corev1.PodRunning}})
					claims.Items = append(claims.Items, corev1.PersistentVolumeClaim{ObjectMeta: m, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}})
				}
				responses := map[string][]byte{"/api/v1/pods": dashboardEncode(b, pods, media), "/api/v1/persistentvolumeclaims": dashboardEncode(b, claims, media)}
				h, _ := dashboardHTTP(b, func(req *http.Request) (*http.Response, error) {
					if body, ok := responses[req.URL.Path]; ok {
						return dashboardResponse(media, body, 200), nil
					}
					return dashboardResponse(runtime.ContentTypeJSON, []byte(`{"items":[]}`), 200), nil
				})
				b.ReportAllocs()
				for b.Loop() {
					s, err := dashboardCall(h)
					if err != nil || s.Pods.Total != 500 || s.Pods.Running != 500 || s.Health == nil {
						b.Fatalf("summary %v %+v", err, s)
					}
				}
			})
		}
	}
}

func TestDashboardStreamParity(t *testing.T) {
	for _, media := range []string{runtime.ContentTypeJSON, runtime.ContentTypeProtobuf} {
		t.Run(media, func(t *testing.T) {
			pods := &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, ListMeta: metav1.ListMeta{Continue: "next+/="}}
			for i := range 48 {
				pod := runningPod("tenant", fmt.Sprint(i))
				fields := &metav1.FieldsV1{}
				fields.SetRawString(fmt.Sprintf(`{"f:field-%d":{}}`, i))
				pod.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "manager", FieldsType: "FieldsV1", FieldsV1: fields}}
				pod.Annotations = map[string]string{"x": strings.Repeat("a", i*417)}
				pod.Spec.Containers = []corev1.Container{{Name: "example", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("17m")}}}}
				pods.Items = append(pods.Items, *pod)
			}
			body := dashboardEncode(t, pods, media)
			_, cs := dashboardHTTP(t, func(req *http.Request) (*http.Response, error) {
				if req.Method != "GET" || req.Header.Get("Impersonate-User") != "alice" || req.Header.Get("Impersonate-Group") != "engineering" || req.URL.Query().Get("limit") != "500" || req.URL.Query().Get("continue") != "prior+/=" || req.URL.Path != "/api/v1/pods" || req.Header.Get("Accept") != runtime.ContentTypeProtobuf+","+runtime.ContentTypeJSON {
					t.Errorf("unexpected request %s %s %v", req.Method, req.URL, req.Header.Values("Accept"))
				}
				return dashboardResponse(media, body, 200), nil
			})
			opts := metav1.ListOptions{Limit: 500, Continue: "prior+/="}
			baseline, err := cs.CoreV1().Pods("").List(t.Context(), opts)
			if err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			budget := newDashboardBudget(remoteDashboardBytes)
			for range remoteDashboardWorkers {
				wg.Go(func() {
					page, next, err := dashboardPage[corev1.Pod](budget.wire.Context(t.Context()), cs, opts, "pods", "PodList")
					if err != nil || next != pods.Continue || !reflect.DeepEqual(page, pointersTo(baseline.Items)) {
						t.Errorf("streamed page differs from typed page, err=%v, next=%q, count=%d", err, next, len(page))
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestDashboardStreamLateRefusal(t *testing.T) {
	for _, media := range []string{runtime.ContentTypeJSON, runtime.ContentTypeProtobuf} {
		for _, code := range []int{401, 403} {
			for _, httpCode := range []int{code, 200} {
				t.Run(fmt.Sprintf("%s/%d/%d", media, code, httpCode), func(t *testing.T) {
					first := dashboardEncode(t, &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, ListMeta: metav1.ListMeta{Continue: "next"}, Items: []corev1.Pod{*runningPod("ns", "x")}}, media)
					reason := metav1.StatusReasonForbidden
					if code == 401 {
						reason = metav1.StatusReasonUnauthorized
					}
					denied := dashboardEncode(t, &metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusFailure, Reason: reason, Code: int32(code)}, media)
					empty := dashboardEncode(t, &corev1.PersistentVolumeClaimList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaimList"}}, media)
					h, _ := dashboardHTTP(t, func(req *http.Request) (*http.Response, error) {
						switch req.URL.Path {
						case "/api/v1/pods":
							if req.URL.Query().Get("continue") == "next" {
								return dashboardResponse(media, denied, httpCode), nil
							}
							return dashboardResponse(media, first, 200), nil
						case "/api/v1/persistentvolumeclaims":
							return dashboardResponse(media, empty, 200), nil
						}
						return dashboardResponse(runtime.ContentTypeJSON, []byte(`{"items":[]}`), 200), nil
					})
					s := remoteSummaryOK(t, h)
					assertRow(t, s, "pods", coverageForbidden, reasonAuthzNamespaced)
					if s.Pods != (PodSummary{}) || s.Health != nil {
						t.Fatal("exposed data after refusal")
					}
				})
			}
		}
	}
}

func TestDashboardStreamInvalidPage(t *testing.T) {
	for _, media := range []string{runtime.ContentTypeJSON, runtime.ContentTypeProtobuf} {
		pods := &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: []corev1.Pod{*runningPod("ns", "x")}}
		body := dashboardEncode(t, pods, media)
		pods.Items = make([]corev1.Pod, 501)
		pages := map[string][]byte{
			"truncated":      body[:len(body)/2],
			"trailing":       append(body, 0xff),
			"too many items": dashboardEncode(t, pods, media),
			"wrong kind":     dashboardEncode(t, &corev1.PersistentVolumeClaimList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaimList"}}, media),
		}
		if media == runtime.ContentTypeJSON {
			pages["invalid continuation"] = []byte(`{"kind":"PodList","apiVersion":"v1","metadata":{"continue":1},"items":[]}`)
			pages["unknown version"] = []byte(`{"kind":"PodList","apiVersion":"wrong/v2","items":[]}`)
			pages["duplicate"] = []byte(`{"apiVersion":"v1","kind":"PodList","items":[],"items":[]}`)
			pages["null item"] = []byte(`{"apiVersion":"v1","kind":"PodList","items":[null]}`)
		} else {
			// The first metadata field is present but empty in both cases.
			empty := []byte{0x0a, 0}
			prefix := body[:4:4]
			pages["duplicate type metadata"] = append(append(prefix, empty...), body[4:]...)
			var env runtime.Unknown
			if err := env.Unmarshal(body[4:]); err != nil {
				t.Fatal(err)
			}
			env.Raw = append(empty, env.Raw...)
			encoded, err := env.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			pages["duplicate list metadata"] = append(prefix, encoded...)
		}
		for name, data := range pages {
			t.Run(media+"/"+name, func(t *testing.T) {
				_, cs := dashboardHTTP(t, func(req *http.Request) (*http.Response, error) { return dashboardResponse(media, data, 200), nil })
				items, next, err := dashboardPage[corev1.Pod](t.Context(), cs, metav1.ListOptions{Limit: 500}, "pods", "PodList")
				if err == nil || len(items) != 0 || next != "" {
					t.Fatal("accepted a malformed page")
				}
			})
		}
	}
}

func TestDashboardStreamCanceled(t *testing.T) {
	for _, media := range []string{runtime.ContentTypeJSON, runtime.ContentTypeProtobuf} {
		ctx, cancel := context.WithCancel(t.Context())
		data := dashboardEncode(t, &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: []corev1.Pod{*runningPod("ns", "x")}}, media)
		_, cs := dashboardHTTP(t, func(req *http.Request) (*http.Response, error) {
			cancel()
			return dashboardResponse(media, data, 200), nil
		})
		items, next, err := dashboardPage[corev1.Pod](ctx, cs, metav1.ListOptions{Limit: 500}, "pods", "PodList")
		cancel()
		if err == nil || len(items) != 0 || next != "" {
			t.Fatal("accepted a canceled page")
		}
	}
}

func TestDashboardStreamJSONEmpty(t *testing.T) {
	for _, data := range []string{
		`{"kind":"PodList","apiVersion":"v1","metadata":{},"items":[]}`,
		`{"kind":"PodList","apiVersion":"v1","items":null}`,
		`{"items":[],"metadata":{"continue":"extra"}}`,
	} {
		_, cs := dashboardHTTP(t, func(*http.Request) (*http.Response, error) {
			return dashboardResponse(runtime.ContentTypeJSON, []byte(data), 200), nil
		})
		opts := metav1.ListOptions{Limit: 500}
		old, err := cs.CoreV1().Pods("").List(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		page, next, err := dashboardPage[corev1.Pod](t.Context(), cs, opts, "pods", "PodList")
		if err != nil || next != old.Continue || len(page) != 0 {
			t.Fatalf("page=%d next=%q err=%v", len(page), next, err)
		}
	}
}

func TestDashboardStreamLateFailure(t *testing.T) {
	for _, media := range []string{runtime.ContentTypeJSON, runtime.ContentTypeProtobuf} {
		first := dashboardEncode(t, &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, ListMeta: metav1.ListMeta{Continue: "next"}, Items: []corev1.Pod{*runningPod("ns", "one")}}, media)
		empty := dashboardEncode(t, &corev1.PersistentVolumeClaimList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaimList"}}, media)
		h, _ := dashboardHTTP(t, func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/api/v1/pods":
				if req.URL.Query().Get("continue") == "next" {
					return dashboardResponse(media, first[:len(first)/2], 200), nil
				}
				return dashboardResponse(media, first, 200), nil
			case "/api/v1/persistentvolumeclaims":
				return dashboardResponse(media, empty, 200), nil
			}
			return dashboardResponse(runtime.ContentTypeJSON, []byte(`{"items":[]}`), 200), nil
		})
		s := remoteSummaryOK(t, h)
		assertRow(t, s, "pods", coveragePartial, reasonUnreachable)
		if s.Pods.Total != 1 || s.Health != nil {
			t.Fatal("failed page changed partial totals or enabled scoring")
		}
	}
}
