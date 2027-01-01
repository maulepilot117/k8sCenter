package policy

import (
	"context"
	"errors"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type remotePages struct {
	dynamic.Interface
	dynamic.NamespaceableResourceInterface
	pages []unstructured.UnstructuredList
	calls int
	fail  error
	t     *testing.T
}

func (r *remotePages) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	if gvr != PolicyReportGVR {
		r.t.Fatalf("wrong resource %v", gvr)
	}
	return r
}

func (r *remotePages) Namespace(ns string) dynamic.ResourceInterface {
	if ns != metav1.NamespaceAll {
		r.t.Fatalf("unexpected namespace %q", ns)
	}
	return r
}

func (r *remotePages) List(ctx context.Context, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	if _, ok := ctx.Deadline(); !ok {
		r.t.Fatal("missing source timeout")
	}
	if opts.Limit != 350 || opts.ResourceVersion != "" || (r.calls == 0 && opts.Continue != "") || (r.calls == 1 && opts.Continue != "next") || r.calls > 1 {
		r.t.Fatalf("page %d: %+v", r.calls, opts)
	}
	r.calls++
	if r.calls == 2 && r.fail != nil {
		return nil, r.fail
	}
	return &r.pages[r.calls-1], nil
}

func TestRemotePolicyPagePublication(t *testing.T) {
	denied := apierrors.NewForbidden(PolicyReportGVR.GroupResource(), "", errors.New("denied"))
	for _, tc := range []struct {
		name    string
		version string
		next    string
		fail    error
	}{
		{"complete", "1", "", nil},
		{"changed", "2", "", nil},
		{"cycle", "1", "next", nil},
		{"denied", "1", "", denied},
		{"expired", "1", "", apierrors.NewResourceExpired("expired")},
		{"gone", "1", "", apierrors.NewNotFound(PolicyReportGVR.GroupResource(), "")},
		{"cancel", "1", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &remotePages{t: t, pages: make([]unstructured.UnstructuredList, 2), fail: tc.fail}
			for i := range d.pages {
				d.pages[i].Items = []unstructured.Unstructured{{Object: map[string]any{}}}
			}
			d.pages[0].SetResourceVersion("1")
			d.pages[0].SetContinue("next")
			d.pages[1].SetResourceVersion(tc.version)
			d.pages[1].SetContinue(tc.next)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			b := remoteData{policies: []NormalizedPolicy{{}}}
			src := remoteSource{gvr: PolicyReportGVR, add: func(batch *remoteData, obj *unstructured.Unstructured) {
				if len(b.policies) != 1 || len(b.violations) != 0 {
					t.Fatal("published before completion")
				}
				if tc.name == "cancel" {
					cancel()
				}
				batch.policies = append(batch.policies, NormalizedPolicy{})
				batch.violations = append(batch.violations, NormalizedViolation{})
			}}
			err := listRemote(ctx, d, src, &sync.Mutex{}, &b)
			if tc.name == "cancel" {
				if !errors.Is(err, context.Canceled) || d.calls != 1 || len(b.policies) != 1 || len(b.violations) != 0 {
					t.Fatalf("cancelled source continued or published data: calls=%d err=%v", d.calls, err)
				}
				return
			}
			if d.calls != 2 {
				t.Fatalf("expected two requests, got %d", d.calls)
			}
			if tc.name == "complete" {
				if err != nil || len(b.policies) != 3 || len(b.violations) != 2 {
					t.Fatalf("incomplete result: %v", err)
				}
			} else if err == nil || len(b.policies) != 1 || len(b.violations) != 0 || (tc.fail != nil && !errors.Is(err, tc.fail)) {
				t.Fatalf("failed page leaked data or lost its error: %v", err)
			}
		})
	}
}
