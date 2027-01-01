package certmanager

import (
	"context"
	"net/http"
	"slices"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

type childPages struct {
	dynamic.NamespaceableResourceInterface
	failure error
	calls   int
}

func (p *childPages) Resource(schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return p
}

func (p *childPages) Namespace(ns string) dynamic.ResourceInterface {
	if ns != "demo" {
		panic("unexpected namespace")
	}
	return p
}

func (p *childPages) List(_ context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	p.calls++
	child := func(name, ns, uid string) unstructured.Unstructured {
		obj := unstructured.Unstructured{}
		obj.SetName(name)
		obj.SetNamespace(ns)
		obj.SetOwnerReferences([]metav1.OwnerReference{{Name: "same-name", UID: types.UID(uid)}})
		return obj
	}
	if o.Limit != 500 {
		panic("unbounded list")
	}
	page := &unstructured.UnstructuredList{}
	page.SetResourceVersion("34")
	if o.Continue == "" {
		page.SetContinue("next")
		page.Items = []unstructured.Unstructured{child("old", "demo", "replaced"), child("foreign", "other", "current"), child("first", "demo", "current")}
	} else if p.failure != nil {
		return nil, p.failure
	} else {
		page.Items = []unstructured.Unstructured{child("last", "demo", "current")}
	}
	return page, nil
}

func TestOwnedResourcesRequiresNamespace(t *testing.T) {
	p := &childPages{}
	got, err := ownedResources(t.Context(), p, ChallengeGVR, "", map[string]bool{"current": true}, normalizeChallenge)
	if err == nil || got == nil || len(got) != 0 || p.calls != 0 {
		t.Fatalf("expected empty result and no requests, got %v, %v, %d calls", got, err, p.calls)
	}
}

func TestOwnedResources(t *testing.T) {
	for _, failure := range []error{nil, apierrors.NewResourceExpired("expired"), apierrors.NewForbidden(schema.GroupResource{Resource: "orders"}, "", nil)} {
		p := &childPages{failure: failure}
		project := func(i *unstructured.Unstructured) string { return i.GetName() }
		_, err := ownedResources(t.Context(), p, OrderGVR, "demo", nil, project)
		if err != nil || p.calls != 0 {
			t.Fatal("listed without eligible parents")
		}
		got, err := ownedResources(t.Context(), p, OrderGVR, "demo", map[string]bool{"current": true}, project)
		if p.calls != 2 || err != failure || got == nil {
			t.Fatalf("unexpected result: %v %v", got, err)
		}
		if failure == nil && !slices.Equal(got, []string{"first", "last"}) || failure != nil && len(got) != 0 {
			t.Fatalf("incorrect or partial result: %v", got)
		}
	}
}

func TestCertificateReplacementDoesNotAdoptOldRequests(t *testing.T) {
	cert := newUnstructuredCert("demo", "web", "issuer")
	cert.SetUID("live")
	request := func(name string, owner types.UID) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("cert-manager.io/v1")
		obj.SetKind("CertificateRequest")
		obj.SetName(name)
		obj.SetUID(types.UID(name))
		obj.SetNamespace("demo")
		obj.SetLabels(map[string]string{"cert-manager.io/certificate-name": "web"})
		if owner != "" {
			obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "cert-manager.io/v1", Kind: "Certificate", Name: "web", UID: owner}})
		}
		return obj
	}
	remote := newFakeCluster(true, cert, request("current", "live"), request("obsolete", "replaced"), request("legacy", ""))
	h, _ := newRemoteHandler(t, false, remote)
	rr := doAs(t, alice, remoteCluster, http.MethodGet, h.HandleGetCertificate, map[string]string{"namespace": "demo", "name": "web"})
	if rr.Code != http.StatusOK {
		t.Fatalf("get: %d %s", rr.Code, rr.Body.String())
	}
	var got []string
	for _, r := range decode[CertificateDetail](t, rr).CertificateRequests {
		got = append(got, r.Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"current", "legacy"}) {
		t.Fatalf("requests = %v", got)
	}
}
