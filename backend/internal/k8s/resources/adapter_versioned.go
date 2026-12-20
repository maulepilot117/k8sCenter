package resources

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"

	"github.com/kubecenter/kubecenter/internal/k8s"
)

// versionedAdapter serves a built-in type that a recent Kubernetes release
// added or promoted. It has no informer, because an informer on a type the
// cluster does not serve never syncs; every read goes to the API server as
// the user, on the local cluster as on a remote one. Each read tries the
// versions newest first, so a 1.37 cluster is read at v1 and an older one at
// whichever beta or alpha it still serves. Writes go through YAML apply.
type versionedAdapter struct {
	ReadOnlyAdapter
	kind          string // URL kind and API resource, e.g. "deviceclasses"
	kindName      string // e.g. "DeviceClass"
	group         string
	versions      []string // newest first
	clusterScoped bool
}

// directOnlyAdapter marks an adapter that has no informer: the CRUD handlers
// read it through ListDirect and GetDirect on every cluster.
type directOnlyAdapter interface{ directOnly() }

func (versionedAdapter) directOnly() {}

func isDirectOnly(a ResourceAdapter) bool {
	_, ok := a.(directOnlyAdapter)
	return ok
}

func (a versionedAdapter) Kind() string        { return a.kind }
func (a versionedAdapter) APIResource() string { return a.kind }
func (a versionedAdapter) DisplayName() string { return a.kindName }
func (a versionedAdapter) ClusterScoped() bool { return a.clusterScoped }

var errNoInformer = errors.New("no informer: read this kind directly")

func (versionedAdapter) ListFromCache(*k8s.InformerManager, string, labels.Selector) ([]any, error) {
	return nil, errNoInformer
}

func (versionedAdapter) GetFromCache(*k8s.InformerManager, string, string) (any, error) {
	return nil, errNoInformer
}

// errNotServed is matched with errors.Is; the error itself is a notServedError.
var errNotServed = errors.New("resource not served")

type notServedError struct{ a versionedAdapter }

func (e notServedError) Is(target error) bool { return target == errNotServed }

func (e notServedError) Error() string {
	return fmt.Sprintf("This cluster does not serve %s. k8sCenter reads it at %s %s, and the cluster serves none of these versions. It needs a newer Kubernetes release, or the API turned on.",
		e.a.kindName, e.a.group, strings.Join(e.a.versions, ", "))
}

// request builds a GET for one version. Namespace and Name validate their
// path segments, so a crafted name cannot climb out of the resource path.
func (a versionedAdapter) request(rc rest.Interface, version, ns, name string) *rest.Request {
	req := rc.Get().AbsPath("/apis", a.group, version).Resource(a.kind).SetHeader("Accept", "application/json")
	if !a.clusterScoped && ns != "" {
		req = req.Namespace(ns)
	}
	if name != "" {
		req = req.Name(name)
	}
	return req
}

func restClientOf(cs kubernetes.Interface) (rest.Interface, error) {
	rc := cs.Discovery().RESTClient()
	if rc == nil {
		// The fake clientset has none; only a real one reaches here in production.
		return nil, errors.New("client has no REST client")
	}
	return rc, nil
}

// listOptionsVersion is where ListOptions is registered in client-go's scheme;
// the discovery REST client has no group version of its own to encode against.
var listOptionsVersion = schema.GroupVersion{Version: "v1"}

// ListDirect lists one page at the newest version the cluster serves. A 404
// on the collection means that version is not served, so the next is tried.
func (a versionedAdapter) ListDirect(ctx context.Context, cs kubernetes.Interface, ns string, opts metav1.ListOptions) ([]any, string, error) {
	rc, err := restClientOf(cs)
	if err != nil {
		return nil, "", err
	}
	for _, v := range a.versions {
		raw, err := a.request(rc, v, ns, "").SpecificallyVersionedParams(&opts, scheme.ParameterCodec, listOptionsVersion).Do(ctx).Raw()
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		var list unstructured.UnstructuredList
		if err := list.UnmarshalJSON(raw); err != nil {
			return nil, "", fmt.Errorf("decode %s list: %w", a.kindName, err)
		}
		out := make([]any, len(list.Items))
		for i := range list.Items {
			out[i] = &list.Items[i]
		}
		return out, list.GetContinue(), nil
	}
	return nil, "", notServedError{a}
}

// GetDirect reads one object at the newest version that has it. A missing
// object and an unserved version both answer 404, and both move on; when
// every version answers 404 the object is not found.
func (a versionedAdapter) GetDirect(ctx context.Context, cs kubernetes.Interface, ns, name string) (any, error) {
	rc, err := restClientOf(cs)
	if err != nil {
		return nil, err
	}
	var notFound error
	for _, v := range a.versions {
		raw, err := a.request(rc, v, ns, name).Do(ctx).Raw()
		if apierrors.IsNotFound(err) {
			notFound = err
			continue
		}
		if err != nil {
			return nil, err
		}
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON(raw); err != nil {
			return nil, fmt.Errorf("decode %s: %w", a.kindName, err)
		}
		return obj, nil
	}
	return nil, notFound
}

func init() {
	const (
		admission = "admissionregistration.k8s.io"
		dra       = "resource.k8s.io"
	)
	vs := func(v ...string) []string { return v }
	admissionVersions := vs("v1", "v1beta1", "v1alpha1")
	draVersions := vs("v1", "v1beta2", "v1beta1", "v1alpha3")
	for _, a := range []versionedAdapter{
		{kind: "validatingadmissionpolicies", kindName: "ValidatingAdmissionPolicy", group: admission, versions: admissionVersions, clusterScoped: true},
		{kind: "validatingadmissionpolicybindings", kindName: "ValidatingAdmissionPolicyBinding", group: admission, versions: admissionVersions, clusterScoped: true},
		{kind: "mutatingadmissionpolicies", kindName: "MutatingAdmissionPolicy", group: admission, versions: admissionVersions, clusterScoped: true},
		{kind: "mutatingadmissionpolicybindings", kindName: "MutatingAdmissionPolicyBinding", group: admission, versions: admissionVersions, clusterScoped: true},
		{kind: "volumeattributesclasses", kindName: "VolumeAttributesClass", group: "storage.k8s.io", versions: vs("v1", "v1beta1", "v1alpha1"), clusterScoped: true},
		{kind: "clustertrustbundles", kindName: "ClusterTrustBundle", group: "certificates.k8s.io", versions: vs("v1", "v1beta1", "v1alpha1"), clusterScoped: true},
		{kind: "podcertificaterequests", kindName: "PodCertificateRequest", group: "certificates.k8s.io", versions: vs("v1", "v1beta1", "v1alpha1")},
		{kind: "storageversionmigrations", kindName: "StorageVersionMigration", group: "storagemigration.k8s.io", versions: vs("v1", "v1beta1", "v1alpha1"), clusterScoped: true},
		{kind: "deviceclasses", kindName: "DeviceClass", group: dra, versions: draVersions, clusterScoped: true},
		{kind: "resourceslices", kindName: "ResourceSlice", group: dra, versions: draVersions, clusterScoped: true},
		{kind: "devicetaintrules", kindName: "DeviceTaintRule", group: dra, versions: draVersions, clusterScoped: true},
		{kind: "resourceclaims", kindName: "ResourceClaim", group: dra, versions: draVersions},
		{kind: "resourceclaimtemplates", kindName: "ResourceClaimTemplate", group: dra, versions: draVersions},
	} {
		Register(a)
	}
}
