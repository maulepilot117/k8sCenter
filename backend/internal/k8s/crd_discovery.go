package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"golang.org/x/sync/singleflight"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apiextensionsinformers "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

const (
	crdResyncPeriod  = 5 * time.Minute
	countCacheTTL    = 30 * time.Second
	countConcurrency = 5
)

// coreAPIDenylist contains API groups that are served by built-in k8s resources
// and must not be exposed through the CRD discovery service.
var coreAPIDenylist = map[string]bool{
	"":                             true, // core (pods, services, etc.)
	"apps":                         true,
	"batch":                        true,
	"autoscaling":                  true,
	"networking.k8s.io":            true,
	"rbac.authorization.k8s.io":    true,
	"storage.k8s.io":               true,
	"apiextensions.k8s.io":         true,
	"admissionregistration.k8s.io": true,
	"coordination.k8s.io":          true,
	"discovery.k8s.io":             true,
	"events.k8s.io":                true,
	"flowcontrol.apiserver.k8s.io": true,
	"node.k8s.io":                  true,
	"policy":                       true,
	"scheduling.k8s.io":            true,
	"certificates.k8s.io":          true,
	"authentication.k8s.io":        true,
	"authorization.k8s.io":         true,
	"apiregistration.k8s.io":       true,
	"resource.k8s.io":              true,
	"internal.apiserver.k8s.io":    true,
	"storagemigration.k8s.io":      true,
}

// CRDInfo holds metadata about a discovered Custom Resource Definition.
type CRDInfo struct {
	Group                    string                                           `json:"group"`
	Version                  string                                           `json:"version"`
	Resource                 string                                           `json:"resource"`
	Kind                     string                                           `json:"kind"`
	Scope                    string                                           `json:"scope"` // "Namespaced" or "Cluster"
	Served                   bool                                             `json:"served"`
	StorageVersion           bool                                             `json:"storageVersion"`
	AdditionalPrinterColumns []apiextensionsv1.CustomResourceColumnDefinition `json:"additionalPrinterColumns,omitempty"`
}

// CRDDiscovery watches CRD resources via an apiextensions informer and maintains
// an in-memory lookup map for discovered CRDs. It caches instance counts with a
// configurable TTL and uses bounded concurrency for count refreshes.
type CRDDiscovery struct {
	informerFactory apiextensionsinformers.SharedInformerFactory
	dynClient       dynamic.Interface
	metadataClient  metadata.Interface
	metadataStream  *rest.RESTClient
	logger          *slog.Logger

	mu   sync.RWMutex
	crds map[string]*CRDInfo // keyed by "group/resource"

	countMu      sync.RWMutex
	countCache   map[string]int
	countUpdated time.Time
	countGroup   singleflight.Group
}

// NewCRDDiscovery creates a CRDDiscovery that uses an apiextensions informer to
// watch CRD resources. The restConfig is used to create the apiextensions client.
func NewCRDDiscovery(restConfig *rest.Config, dynClient dynamic.Interface, logger *slog.Logger) (*CRDDiscovery, error) {
	apiextClient, err := apiextensionsclient.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("creating apiextensions client: %w", err)
	}

	// The same local service account counts objects. client-go requests
	// PartialObjectMetadataList with JSON fallback for APIs without negotiation.
	// Share transport, credentials and throttling between the one-item
	// metadata probe and any streamed continuations it requires.
	config := metadata.ConfigFor(restConfig)
	stream, err := rest.UnversionedRESTClientFor(config)
	if err != nil {
		return nil, fmt.Errorf("creating CRD metadata stream: %w", err)
	}
	config.RateLimiter = stream.GetRateLimiter()
	meta, err := metadata.NewForConfigAndClient(config, stream.Client)
	if err != nil {
		return nil, fmt.Errorf("creating CRD metadata client: %w", err)
	}
	factory := apiextensionsinformers.NewSharedInformerFactory(apiextClient, crdResyncPeriod)

	d := &CRDDiscovery{
		informerFactory: factory,
		dynClient:       dynClient,
		metadataClient:  meta,
		metadataStream:  stream,
		logger:          logger,
		crds:            make(map[string]*CRDInfo),
		countCache:      make(map[string]int),
	}

	informer := factory.Apiextensions().V1().CustomResourceDefinitions().Informer()
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { d.onCRDAdd(obj) },
		UpdateFunc: func(_, obj interface{}) { d.onCRDAdd(obj) },
		DeleteFunc: func(obj interface{}) { d.onCRDDelete(obj) },
	}); err != nil {
		return nil, fmt.Errorf("adding CRD event handler: %w", err)
	}

	logger.Info("CRD discovery created")
	return d, nil
}

// Start begins the apiextensions informer in a goroutine. The informer stops
// when the context is cancelled.
func (d *CRDDiscovery) Start(ctx context.Context) {
	d.informerFactory.Start(ctx.Done())
	d.informerFactory.WaitForCacheSync(ctx.Done())
	d.logger.Info("CRD discovery informer synced", "crdCount", len(d.crds))
}

// ListCRDs returns all discovered CRDs grouped by API group.
// Core API groups are excluded.
func (d *CRDDiscovery) ListCRDs() map[string][]*CRDInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()

	result := make(map[string][]*CRDInfo)
	for _, info := range d.crds {
		result[info.Group] = append(result[info.Group], info)
	}
	return result
}

// ResolveGVR returns the GroupVersionResource for a given group and resource name.
// Returns false if the group is denied (core API) or the CRD is not found.
func (d *CRDDiscovery) ResolveGVR(group, resource string) (schema.GroupVersionResource, bool) {
	if coreAPIDenylist[group] {
		return schema.GroupVersionResource{}, false
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	key := group + "/" + resource
	info, ok := d.crds[key]
	if !ok {
		return schema.GroupVersionResource{}, false
	}
	return schema.GroupVersionResource{
		Group:    info.Group,
		Version:  info.Version,
		Resource: info.Resource,
	}, true
}

// GetCRDInfo returns the CRDInfo for a given group and resource, or nil if not found
// or denied.
func (d *CRDDiscovery) GetCRDInfo(group, resource string) *CRDInfo {
	if coreAPIDenylist[group] {
		return nil
	}

	d.mu.RLock()
	defer d.mu.RUnlock()

	return d.crds[group+"/"+resource]
}

// IsNamespaced returns true if the CRD with the given group and resource is
// namespace-scoped. Returns false for cluster-scoped CRDs or if the CRD is not found.
func (d *CRDDiscovery) IsNamespaced(group, resource string) bool {
	info := d.GetCRDInfo(group, resource)
	if info == nil {
		return false
	}
	return info.Scope == "Namespaced"
}

// GetCounts returns cached instance counts for all discovered CRDs. If the cache
// is older than countCacheTTL, it refreshes counts using bounded concurrency.
//
// The service account counts once for all users. HandleCRDCounts filters
// the returned copy by each user's cluster-wide list access.
func (d *CRDDiscovery) GetCounts(ctx context.Context) map[string]int {
	d.countMu.RLock()
	if time.Since(d.countUpdated) < countCacheTTL && len(d.countCache) > 0 {
		result := maps.Clone(d.countCache)
		d.countMu.RUnlock()
		return result
	}
	d.countMu.RUnlock()

	refresh := func() (any, error) {
		// Snapshot current CRDs under read lock.
		d.mu.RLock()
		gvrs := make(map[string]schema.GroupVersionResource, len(d.crds))
		for key, info := range d.crds {
			gvrs[key] = schema.GroupVersionResource{
				Group:    info.Group,
				Version:  info.Version,
				Resource: info.Resource,
			}
		}
		d.mu.RUnlock()

		counts := d.fetchCounts(ctx, gvrs)
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// A delete or version change may have overtaken a slow list. Keep
		// the discovery snapshot stable through publication, never across I/O.
		d.mu.RLock()
		defer d.mu.RUnlock()
		for key := range counts {
			if info := d.crds[key]; info == nil || info.Version != gvrs[key].Version {
				delete(counts, key)
			}
		}
		d.countMu.Lock()
		// onCRDDelete mutates the cache while waiters copy the flight result.
		d.countCache = maps.Clone(counts)
		d.countUpdated = time.Now()
		d.countMu.Unlock()

		return counts, nil
	}

	// If the leader canceled its batch, live waiters can start a fresh
	// flight. Ordinary per-resource errors still omit only those resources.
	for ctx.Err() == nil {
		v, err, _ := d.countGroup.Do("counts", refresh)
		if err == nil {
			return maps.Clone(v.(map[string]int))
		}
	}
	return map[string]int{}
}

// fetchCounts queries instance counts for the given GVRs with bounded concurrency.
func (d *CRDDiscovery) fetchCounts(ctx context.Context, gvrs map[string]schema.GroupVersionResource) map[string]int {
	type request struct {
		key string
		gvr schema.GroupVersionResource
	}
	counts := make(map[string]int, len(gvrs))
	var mu sync.Mutex
	jobs := make(chan request)
	var wg sync.WaitGroup
	for range min(countConcurrency, len(gvrs)) {
		wg.Go(func() {
			for job := range jobs {
				if ctx.Err() != nil {
					return
				}
				recoverutil.Safe(d.logger, "CRD instance count", func() {
					count, err := d.countInstances(ctx, job.gvr)
					if err != nil {
						d.logger.Debug("failed to count CRD instances", "gvr", job.gvr.String(), "error", err)
						return
					}
					mu.Lock()
					counts[job.key] = count
					mu.Unlock()
				})
			}
		})
	}
send:
	for k, gvr := range gvrs {
		select {
		case <-ctx.Done():
			break send
		case jobs <- request{k, gvr}:
		}
	}
	close(jobs)
	wg.Wait()
	return counts
}

// smallCRDValue stops at the first indication that the probe is large.
// Bound both traversal and recursion without serializing object contents.
func smallCRDValue(v any) bool {
	left := 4096
	var visit func(any, int) bool
	visit = func(x any, level int) bool {
		left -= 16
		if left < 0 || level > 16 {
			return false
		}
		switch x := x.(type) {
		case string:
			left -= len(x)
		case []any:
			for _, child := range x {
				if !visit(child, level+1) {
					return false
				}
			}
		case map[string]any:
			for key, child := range x {
				left -= len(key)
				if !visit(child, level+1) {
					return false
				}
			}
		}
		return left >= 0
	}
	return visit(v, 0)
}

// countInstances starts cheap. If remainingItemCount is absent, continue
// that snapshot up to the display cap. Never publish a partial count.
func (d *CRDDiscovery) countInstances(ctx context.Context, g schema.GroupVersionResource) (int, error) {
	const displayCap = 10000
	opts := metav1.ListOptions{Limit: 1}
	seen := map[string]bool{}
	count := 0
	var version string
	limit := projectedPageSize
	stream := d.metadataStream
	if stream != nil {
		limit = streamedControllerLimit
	} else if d.metadataClient != nil {
		limit = RemoteListPageSize
	}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		var n int
		var next, pageVersion string
		var remaining *int64
		if stream != nil && opts.Continue != "" {
			nItems, meta, err := streamCRDCountPage(ctx, stream, g, opts)
			if apierrors.IsNotAcceptable(err) {
				// A protobuf-only server may reject JSON. Retry this same
				// continuation via client-go with its smaller page size.
				stream = nil
				limit = RemoteListPageSize
				opts.Limit = min(opts.Limit, RemoteListPageSize)
				continue
			}
			if err != nil {
				return 0, err
			}
			n, next, remaining, pageVersion = nItems, meta.Continue, meta.RemainingItemCount, meta.ResourceVersion
		} else if d.metadataClient != nil {
			list, err := d.metadataClient.Resource(g).List(ctx, opts)
			if err != nil {
				return 0, err
			}
			pageVersion = list.ResourceVersion
			n, next, remaining = len(list.Items), list.Continue, list.RemainingItemCount
		} else {
			// Injected dynamic clients may not have an associated REST config.
			list, err := d.dynClient.Resource(g).List(ctx, opts)
			if err != nil {
				return 0, err
			}
			pageVersion = list.GetResourceVersion()
			n, next, remaining = len(list.Items), list.GetContinue(), list.GetRemainingItemCount()
			// A small probe permits wider pages without changing the common
			// one-request count. Revert on any large sample. This estimates
			// payload, not a server-enforced byte limit.
			if remaining == nil && next != "" && (opts.Continue == "" || limit > projectedPageSize) {
				limit = RemoteListPageSize
				for i := range list.Items {
					if !smallCRDValue(list.Items[i].Object) {
						limit = projectedPageSize
						break
					}
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if opts.Continue != "" && pageVersion != version {
			return 0, fmt.Errorf("CRD resource version changed between pages")
		}
		version = pageVersion
		count += n
		if remaining != nil && *remaining >= 0 {
			return count + int(*remaining), nil
		}
		if next == "" || count >= displayCap {
			return min(count, displayCap), nil
		}
		if seen[next] {
			return 0, fmt.Errorf("repeated CRD count continuation token")
		}
		seen[next] = true
		if stream != nil && pageVersion == "" {
			return 0, fmt.Errorf("missing CRD resource version on continuation")
		}
		// Keep the single-object remainingItemCount probe. Only the fallback
		// walks pages. Full unstructured objects need a smaller bound.
		opts.Limit = int64(min(limit, displayCap-count))
		opts.Continue = next
	}
}

// onCRDAdd processes a CRD add or update event from the informer.
func (d *CRDDiscovery) onCRDAdd(obj interface{}) {
	crd, ok := obj.(*apiextensionsv1.CustomResourceDefinition)
	if !ok {
		d.logger.Warn("CRD informer received non-CRD object", "type", fmt.Sprintf("%T", obj))
		return
	}

	group := crd.Spec.Group
	if coreAPIDenylist[group] {
		return
	}

	info := crdInfoFromSpec(crd)
	if info == nil {
		return
	}

	key := info.Group + "/" + info.Resource

	d.mu.Lock()
	d.crds[key] = info
	d.mu.Unlock()

	d.logger.Info("CRD discovered", "group", info.Group, "resource", info.Resource, "kind", info.Kind, "scope", info.Scope)
}

// onCRDDelete processes a CRD delete event from the informer, including
// tombstone unwrapping for missed delete events.
func (d *CRDDiscovery) onCRDDelete(obj interface{}) {
	// Handle tombstone (DeletedFinalStateUnknown) for missed deletes.
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}

	crd, ok := obj.(*apiextensionsv1.CustomResourceDefinition)
	if !ok {
		d.logger.Warn("CRD delete: could not cast object", "type", fmt.Sprintf("%T", obj))
		return
	}

	resource := crd.Spec.Names.Plural
	group := crd.Spec.Group
	key := group + "/" + resource

	d.mu.Lock()
	delete(d.crds, key)
	d.mu.Unlock()

	d.countMu.Lock()
	delete(d.countCache, key)
	d.countMu.Unlock()

	d.logger.Info("CRD removed", "group", group, "resource", resource)
}

// crdInfoFromSpec extracts CRDInfo from a CRD spec, selecting the served storage
// version. Returns nil if no served version is found.
func crdInfoFromSpec(crd *apiextensionsv1.CustomResourceDefinition) *CRDInfo {
	var servedVersion *apiextensionsv1.CustomResourceDefinitionVersion
	for i := range crd.Spec.Versions {
		v := &crd.Spec.Versions[i]
		if !v.Served {
			continue
		}
		if v.Storage {
			servedVersion = v
			break
		}
		if servedVersion == nil {
			servedVersion = v
		}
	}

	if servedVersion == nil {
		return nil
	}

	scope := "Namespaced"
	if crd.Spec.Scope == apiextensionsv1.ClusterScoped {
		scope = "Cluster"
	}

	return &CRDInfo{
		Group:                    crd.Spec.Group,
		Version:                  servedVersion.Name,
		Resource:                 crd.Spec.Names.Plural,
		Kind:                     crd.Spec.Names.Kind,
		Scope:                    scope,
		Served:                   servedVersion.Served,
		StorageVersion:           servedVersion.Storage,
		AdditionalPrinterColumns: servedVersion.AdditionalPrinterColumns,
	}
}
