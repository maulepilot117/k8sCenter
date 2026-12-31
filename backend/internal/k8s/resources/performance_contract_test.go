package resources

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
)

type measuredMeta struct {
	metav1.ObjectMeta
	reads int
}

func (m *measuredMeta) GetObjectMeta() metav1.Object { m.reads++; return &m.ObjectMeta }

func TestPageComputesEachJoinedKeyOnce(t *testing.T) {
	items := []any{}
	for _, ns := range []string{"ab", "a", "a-1", "a0", ""} {
		items = append(items, &measuredMeta{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "z"}})
	}
	page, next := paginateAny(items, 2, "invalid")
	// '-' precedes the slash, which precedes '0'. Comparing tuples changes this order.
	if len(page) != 2 || page[0].(*measuredMeta).Namespace != "a-1" || page[1].(*measuredMeta).Namespace != "a" || next != "2" {
		t.Fatal("unexpected first page", page, next)
	}
	for _, item := range items {
		if item.(*measuredMeta).reads > 1 {
			t.Fatal("repeated key extraction")
		}
	}
	page, next = paginateAny(items, 2, next)
	if len(page) != 2 || page[0].(*measuredMeta).Namespace != "a0" || page[1].(*measuredMeta).Namespace != "ab" || next != "4" {
		t.Fatal("unexpected second page")
	}
}

func TestMaskedSecretIndependentAndRedacted(t *testing.T) {
	for _, s := range []*corev1.Secret{{}, {Data: map[string][]byte{}, StringData: map[string]string{}}, benchmarkSecret()} {
		if len(s.Data) > 0 {
			s.Data["y"] = nil
			s.StringData = map[string]string{"key": "synthetic"}
		}
		original := s.DeepCopy()
		got := maskedSecret(s)
		want := s.DeepCopy()
		delete(want.Annotations, lastAppliedConfigAnnotation)
		for k := range want.Data {
			want.Data[k] = []byte("****")
		}
		for k := range want.StringData {
			want.StringData[k] = "****"
		}
		a, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		z, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) || string(a) != string(z) {
			t.Fatal("masked object changed")
		}
		if len(got.Data) > 0 {
			got.Data["x"][0] = '!'
			got.StringData["key"] = "edited"
			got.Annotations["keep"] = "edited"
			if string(got.Data["y"]) != "****" {
				t.Fatal("shared masks")
			}
		}
		if !reflect.DeepEqual(s, original) {
			t.Fatal("source mutated")
		}
	}
}

func TestRemoteCountDoesNotAggregatePages(t *testing.T) {
	h := &Handler{}
	f := &countFixture{page: make([]any, 500)}
	allocs := testing.AllocsPerRun(5, func() {
		f.calls = 0
		n, cut, denied, err := h.countRemoteKind(t.Context(), nil, "demo", f, countCheck{kind: "pods"})
		if err != nil || n != 5000 || cut || denied || f.calls != 10 {
			t.Fatal("incomplete count")
		}
	})
	if allocs > 2 {
		t.Fatalf("aggregation still allocates %.0f times for predecoded pages", allocs)
	}
}

type lateFailure struct {
	ResourceAdapter
	calls   int
	failure error
}

func (a *lateFailure) ListDirect(_ context.Context, _ kubernetes.Interface, namespace string, opts metav1.ListOptions) ([]any, string, error) {
	a.calls++
	if namespace != "demo" || opts.Limit != 500 || (a.calls > 1 && opts.Continue != "next") {
		return nil, "", errors.New("request scope or paging changed")
	}
	if a.calls == 2 && a.failure != nil {
		return nil, "", a.failure
	}
	return make([]any, 500), "next", nil
}

func TestRemoteCountPreservesDenialErrorsAndCap(t *testing.T) {
	h := &Handler{Logger: slog.Default()}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("denied"))
	for _, failure := range []error{forbidden, context.Canceled, nil} {
		a := &lateFailure{failure: failure}
		n, cut, denied, err := h.countRemoteKind(t.Context(), nil, "cluster", a, countCheck{kind: "pods", ns: "demo"})
		switch failure {
		case forbidden:
			if n != 0 || cut || !denied || err != nil {
				t.Fatal("late denial leaked a partial count")
			}
		case nil:
			if n != 5000 || !cut || denied || err != nil || a.calls != 10 {
				t.Fatal("lost paging cap")
			}
		default:
			if n != 0 || cut || denied || err != failure {
				t.Fatal("partial count on error")
			}
		}
	}
}

func TestOutOfRangePageDoesNotReadMetadata(t *testing.T) {
	item := &measuredMeta{}
	page, next := paginateAny([]any{item}, 100, "1")
	if len(page) != 0 || next != "" || item.reads != 0 {
		t.Fatalf("spent %d metadata reads serving an empty page", item.reads)
	}
}

func TestPageKeepsCallerOrderAndIsolatesResults(t *testing.T) {
	items := benchmarkPods()[:100]
	original := append([]any(nil), items...)
	seen := make(map[any]bool)
	last, token := "", ""
	for {
		page, next := paginateAny(items, 7, token)
		for _, v := range page {
			key := objectKey(v)
			if seen[v] || key <= last {
				t.Fatalf("duplicate or unordered key %q", key)
			}
			seen[v] = true
			last = key
		}
		if len(page) > 0 {
			page[0] = nil
		}
		if next == "" {
			break
		}
		token = next
	}
	if len(seen) != len(items) || !reflect.DeepEqual(original, items) {
		t.Fatal("lost entries or changed source")
	}
}
