package servicemesh

import (
	"context"
	"slices"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/kubecenter/kubecenter/internal/recoverutil"
)

const (
	meshListTimeout = 5 * time.Second
	meshListCap     = 2000
)

// istioCRD bundles a GVR with the Kind name used for composite IDs and
// the per-kind normalizer dispatch. Keeping the two together prevents
// the list path and the normalize path from drifting out of sync.
type istioCRD struct {
	GVR  schema.GroupVersionResource
	Kind string
}

var (
	// istioRouteCRDs are the routing-shaped CRDs normalized into TrafficRoute.
	istioRouteCRDs = []istioCRD{
		{IstioVirtualServiceGVR, "VirtualService"},
		{IstioDestinationRuleGVR, "DestinationRule"},
		{IstioGatewayGVR, "Gateway"},
	}

	// istioPolicyCRDs are the security-shaped CRDs normalized into MeshedPolicy.
	istioPolicyCRDs = []istioCRD{
		{IstioPeerAuthenticationGVR, "PeerAuthentication"},
		{IstioAuthorizationPolicyGVR, "AuthorizationPolicy"},
	}
)

// IstioListResult carries partial results from a parallel list across all
// Istio CRDs. Per-CRD errors (e.g., 403 for one kind) are collected in Errors
// so the caller can surface an error annotation without failing the request.
type IstioListResult struct {
	Routes   []TrafficRoute
	Policies []MeshedPolicy
	Errors   map[string]string // Kind → error message
}

// ListIstio fetches every Istio route and policy CRD from the given namespace
// (pass "" for cluster-wide) in parallel. Each list call has a meshListTimeout
// budget and a meshListCap limit; errors for any individual CRD are recorded
// in the result's Errors map so partial data still flows to the UI.
func ListIstio(ctx context.Context, dynClient dynamic.Interface, namespace string) IstioListResult {
	result := IstioListResult{Errors: map[string]string{}}
	var wg sync.WaitGroup
	routes := make([][]TrafficRoute, len(istioRouteCRDs))
	policies := make([][]MeshedPolicy, len(istioPolicyCRDs))
	failures := make([]error, len(routes)+len(policies))
	opts := metav1.ListOptions{Limit: meshListCap}
	// Each goroutine owns one result slot until Wait returns.
	for i, c := range istioRouteCRDs {
		wg.Go(func() {
			recoverutil.Safe(nil, "servicemesh istio list routes", func() {
				items, err := listCRD(ctx, dynClient, c.GVR, namespace, opts)
				if err != nil {
					failures[i] = err
					return
				}
				routes[i] = make([]TrafficRoute, 0, len(items))
				for j := range items {
					routes[i] = append(routes[i], normalizeIstioRoute(&items[j], c.Kind))
				}
			})
		})
	}
	for i, c := range istioPolicyCRDs {
		wg.Go(func() {
			recoverutil.Safe(nil, "servicemesh istio list policies", func() {
				items, err := listCRD(ctx, dynClient, c.GVR, namespace, opts)
				if err != nil {
					failures[len(routes)+i] = err
					return
				}
				policies[i] = make([]MeshedPolicy, 0, len(items))
				for j := range items {
					policies[i] = append(policies[i], normalizeIstioPolicy(&items[j], c.Kind))
				}
			})
		})
	}
	wg.Wait()
	result.Routes = slices.Concat(routes...)
	result.Policies = slices.Concat(policies...)
	for i, c := range slices.Concat(istioRouteCRDs, istioPolicyCRDs) {
		if err := failures[i]; err != nil {
			result.Errors[c.Kind] = err.Error()
		}
	}
	return result
}

// listCRD performs a single dynamic-client List with a per-call timeout and
// enforces the mesh-wide item cap. It's shared across Istio and (eventually)
// Linkerd adapters because both have the same rate-limit + timeout + cap
// requirements per the plan.
func listCRD(ctx context.Context, dynClient dynamic.Interface, gvr schema.GroupVersionResource, namespace string, opts metav1.ListOptions) ([]unstructured.Unstructured, error) {
	callCtx, cancel := context.WithTimeout(ctx, meshListTimeout)
	defer cancel()

	list, err := dynClient.Resource(gvr).Namespace(namespace).List(callCtx, opts)
	if err != nil {
		return nil, err
	}
	items := list.Items
	if len(items) > meshListCap {
		items = items[:meshListCap]
	}
	return items, nil
}
