package velero

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/k8s"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/rest/fake"
)

func locationClient(t testing.TB, reply func(resource string, limit, start int) (int, string)) dynamic.Interface {
	t.Helper()
	rt := fake.CreateHTTPClient(func(r *http.Request) (*http.Response, error) {
		resource, ok := strings.CutPrefix(r.URL.Path, "/apis/velero.io/v1/namespaces/velero/")
		if !ok || r.Method != http.MethodGet || (resource != BackupStorageLocationGVR.Resource && resource != VolumeSnapshotLocationGVR.Resource) {
			return nil, fmt.Errorf("unexpected probe %s %s", r.Method, r.URL.Path)
		}
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		start, _ := strconv.Atoi(q.Get("continue"))
		code, body := reply(resource, limit, start)
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}).Transport
	client, err := dynamic.NewForConfig(&rest.Config{Host: "https://fixture.invalid", Transport: rt, QPS: -1})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestLocationCounts(t *testing.T) {
	const head = `{"kind":"List","apiVersion":"v1","metadata":{"resourceVersion":"1"`
	const one = `},"items":[{"metadata":{"name":"a"}}]}`
	const two = `},"items":[{},{}]}`
	const first = head + `,"continue":"1"` + one
	for _, tc := range []struct {
		name              string
		page, final       string
		code, want, calls int
	}{
		{"empty", head + `},"items":[]}`, "", 200, 0, 1},
		{"small", head + one, "", 200, 1, 1},
		{"unversioned", `{"kind":"List","apiVersion":"v1","metadata":{"continue":"1","remainingItemCount":9` + one, "", 200, 0, 1},
		{"remaining", head + `,"continue":"1","remainingItemCount":4999` + one, "", 200, 5000, 1},
		{"walk", first, head + two, 200, 3, 2},
		{"negative", head + `,"continue":"1","remainingItemCount":-1` + one, head + two, 200, 3, 2},
		{"overflow", head + `,"continue":"1","remainingItemCount":9223372036854775807` + one, head + two, 200, 3, 2},
		{"denied", first, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`, 403, 0, 2},
		{"expired", first, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Expired","code":410}`, 410, 0, 2},
		{"drift", first, `{"kind":"List","apiVersion":"v1","metadata":{"resourceVersion":"2","continue":"2","remainingItemCount":1` + two, 200, 0, 2},
		{"repeat", first, first, 200, 0, 2},
	} {
		for _, g := range []string{BackupStorageLocationGVR.Resource, VolumeSnapshotLocationGVR.Resource} {
			t.Run(tc.name+"/"+g, func(t *testing.T) {
				calls := 0
				client := locationClient(t, func(resource string, limit, start int) (int, string) {
					if limit != 250 {
						t.Errorf("unexpected limit %d", limit)
					}
					if resource != g {
						return 200, head + two
					}
					calls++
					if calls == 1 && start == 0 {
						return 200, tc.page
					}
					if calls == 2 && start == 1 {
						return tc.code, tc.final
					}
					t.Errorf("unexpected request %d cursor %d", calls, start)
					return 500, ""
				})
				got, other := locationCounts(t.Context(), client)
				if g == VolumeSnapshotLocationGVR.Resource {
					got, other = other, got
				}
				if got != tc.want || other != 2 || calls != tc.calls {
					t.Fatalf("got %d, other %d, calls %d, want %d, 2, %d", got, other, calls, tc.want, tc.calls)
				}
			})
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := locationClient(t, func(_ string, _, _ int) (int, string) {
		cancel()
		return 200, head + one
	})
	if n, err := k8s.CountInventory(ctx, client, BackupStorageLocationGVR, veleroNamespace); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %d %v", n, err)
	}
}
