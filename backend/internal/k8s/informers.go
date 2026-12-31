package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	admissionregistrationv1listers "k8s.io/client-go/listers/admissionregistration/v1"
	appsv1listers "k8s.io/client-go/listers/apps/v1"
	autoscalingv2listers "k8s.io/client-go/listers/autoscaling/v2"
	batchv1listers "k8s.io/client-go/listers/batch/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	discoveryv1listers "k8s.io/client-go/listers/discovery/v1"
	networkingv1listers "k8s.io/client-go/listers/networking/v1"
	policyv1listers "k8s.io/client-go/listers/policy/v1"
	rbacv1listers "k8s.io/client-go/listers/rbac/v1"
	storagev1listers "k8s.io/client-go/listers/storage/v1"
	"k8s.io/client-go/tools/cache"
)

const defaultResyncPeriod = 5 * time.Minute

// CiliumPolicyGVR is the GroupVersionResource for CiliumNetworkPolicy.
// Defined here (not in resources/cilium.go) to avoid circular imports.
var CiliumPolicyGVR = schema.GroupVersionResource{
	Group:    "cilium.io",
	Version:  "v2",
	Resource: "ciliumnetworkpolicies",
}

// CRDNormalizer converts an unstructured CRD object into a domain type for WebSocket broadcast.
type CRDNormalizer func(obj *unstructured.Unstructured) (any, error)

// crdWatch tracks a single CRD dynamic informer with its own lifecycle.
type crdWatch struct {
	factory dynamicinformer.DynamicSharedInformerFactory
	cancel  context.CancelFunc
}

// InformerManager wraps typed and dynamic informer factories and manages their lifecycle.
type InformerManager struct {
	factory      informers.SharedInformerFactory
	countIndexes map[string]cache.Indexer
	dynClient    dynamic.Interface
	logger       *slog.Logger

	crdMu      sync.RWMutex
	crdWatches map[schema.GroupVersionResource]*crdWatch
}

// NewInformerManager creates a new InformerManager with informers for all
// resource types KubeCenter needs to watch. The dynClient parameter may be nil
// if the dynamic client failed to initialize.
func NewInformerManager(clientset kubernetes.Interface, dynClient dynamic.Interface, logger *slog.Logger) *InformerManager {
	factory := informers.NewSharedInformerFactory(clientset, defaultResyncPeriod)

	indexes := make(map[string]cache.Indexer)
	// Pre-register informers so the factory knows what to start.
	// Core resources
	indexes["pods"] = factory.Core().V1().Pods().Informer().GetIndexer()
	indexes["services"] = factory.Core().V1().Services().Informer().GetIndexer()
	indexes["configmaps"] = factory.Core().V1().ConfigMaps().Informer().GetIndexer()
	// Secrets are intentionally NOT cached in the informer. They are fetched
	// on-demand via the impersonated client to avoid holding all cluster
	// secrets in process memory.
	indexes["namespaces"] = factory.Core().V1().Namespaces().Informer().GetIndexer()
	indexes["nodes"] = factory.Core().V1().Nodes().Informer().GetIndexer()
	indexes["persistentvolumeclaims"] = factory.Core().V1().PersistentVolumeClaims().Informer().GetIndexer()
	indexes["persistentvolumes"] = factory.Core().V1().PersistentVolumes().Informer().GetIndexer()
	factory.Core().V1().Events().Informer()
	indexes["resourcequotas"] = factory.Core().V1().ResourceQuotas().Informer().GetIndexer()
	indexes["limitranges"] = factory.Core().V1().LimitRanges().Informer().GetIndexer()
	indexes["serviceaccounts"] = factory.Core().V1().ServiceAccounts().Informer().GetIndexer()

	// Apps resources
	indexes["deployments"] = factory.Apps().V1().Deployments().Informer().GetIndexer()
	indexes["replicasets"] = factory.Apps().V1().ReplicaSets().Informer().GetIndexer()
	indexes["statefulsets"] = factory.Apps().V1().StatefulSets().Informer().GetIndexer()
	indexes["daemonsets"] = factory.Apps().V1().DaemonSets().Informer().GetIndexer()

	// Batch resources
	indexes["jobs"] = factory.Batch().V1().Jobs().Informer().GetIndexer()
	indexes["cronjobs"] = factory.Batch().V1().CronJobs().Informer().GetIndexer()

	// Policy resources
	indexes["poddisruptionbudgets"] = factory.Policy().V1().PodDisruptionBudgets().Informer().GetIndexer()

	// Networking resources
	indexes["ingresses"] = factory.Networking().V1().Ingresses().Informer().GetIndexer()
	indexes["networkpolicies"] = factory.Networking().V1().NetworkPolicies().Informer().GetIndexer()

	// Discovery resources
	indexes["endpointslices"] = factory.Discovery().V1().EndpointSlices().Informer().GetIndexer()

	// RBAC resources (read-only viewer)
	indexes["roles"] = factory.Rbac().V1().Roles().Informer().GetIndexer()
	indexes["clusterroles"] = factory.Rbac().V1().ClusterRoles().Informer().GetIndexer()
	indexes["rolebindings"] = factory.Rbac().V1().RoleBindings().Informer().GetIndexer()
	indexes["clusterrolebindings"] = factory.Rbac().V1().ClusterRoleBindings().Informer().GetIndexer()

	// Autoscaling resources
	indexes["horizontalpodautoscalers"] = factory.Autoscaling().V2().HorizontalPodAutoscalers().Informer().GetIndexer()

	// Storage resources (cluster-scoped)
	indexes["storageclasses"] = factory.Storage().V1().StorageClasses().Informer().GetIndexer()
	factory.Storage().V1().CSIDrivers().Informer()

	// Admission registration resources (cluster-scoped, read-only)
	factory.Admissionregistration().V1().ValidatingWebhookConfigurations().Informer()
	factory.Admissionregistration().V1().MutatingWebhookConfigurations().Informer()

	mgr := &InformerManager{
		factory:      factory,
		countIndexes: indexes,
		dynClient:    dynClient,
		logger:       logger,
		crdWatches:   make(map[schema.GroupVersionResource]*crdWatch),
	}

	logger.Info("informer manager created",
		"typedResources", 31,
		"resyncPeriod", defaultResyncPeriod,
	)

	return mgr
}

// IndexedCount reads the live store after the caller's authorization gate.
// ListKeys skips object lookup. For a single namespace ByIndex takes one
// snapshot of references; IndexKeys would sort every key. Neither path
// allocates a typed list or maintains an asynchronously stale second count.
func (m *InformerManager) IndexedCount(kind, namespace string) (int, bool) {
	idx := m.countIndexes[kind]
	if idx == nil {
		return 0, false
	}
	if namespace == "" {
		return len(idx.ListKeys()), true
	}
	items, err := idx.ByIndex(cache.NamespaceIndex, namespace)
	return len(items), err == nil
}

// Start begins all registered informers. Call this once after creating the manager.
func (m *InformerManager) Start(ctx context.Context) {
	m.factory.Start(ctx.Done())
	m.logger.Info("informers started")
}

// WaitForSync blocks until all informer caches are synced or the context is cancelled.
func (m *InformerManager) WaitForSync(ctx context.Context) error {
	m.logger.Info("waiting for informer cache sync")

	synced := m.factory.WaitForCacheSync(ctx.Done())
	for resource, ok := range synced {
		if !ok {
			return fmt.Errorf("informer cache sync failed for %v", resource)
		}
	}

	m.logger.Info("all informer caches synced")
	return nil
}

// Factory returns the underlying SharedInformerFactory for direct access to listers.
func (m *InformerManager) Factory() informers.SharedInformerFactory {
	return m.factory
}

// CiliumNetworkPolicies returns the dynamic lister for CiliumNetworkPolicy CRDs.
// Returns nil if the Cilium CRD watch has not been started via WatchCRD.
func (m *InformerManager) CiliumNetworkPolicies() cache.GenericLister {
	return m.CRDLister(CiliumPolicyGVR)
}

// CRDLister returns the GenericLister for a dynamically-watched CRD.
// Returns nil if no watch exists for the given GVR.
func (m *InformerManager) CRDLister(gvr schema.GroupVersionResource) cache.GenericLister {
	m.crdMu.RLock()
	w, exists := m.crdWatches[gvr]
	m.crdMu.RUnlock()
	if !exists {
		return nil
	}
	return w.factory.ForResource(gvr).Lister()
}

// Typed lister accessors — Core

func (m *InformerManager) Pods() corev1listers.PodLister {
	return m.factory.Core().V1().Pods().Lister()
}

func (m *InformerManager) Services() corev1listers.ServiceLister {
	return m.factory.Core().V1().Services().Lister()
}

func (m *InformerManager) ConfigMaps() corev1listers.ConfigMapLister {
	return m.factory.Core().V1().ConfigMaps().Lister()
}

func (m *InformerManager) Namespaces() corev1listers.NamespaceLister {
	return m.factory.Core().V1().Namespaces().Lister()
}

func (m *InformerManager) Nodes() corev1listers.NodeLister {
	return m.factory.Core().V1().Nodes().Lister()
}

func (m *InformerManager) PersistentVolumeClaims() corev1listers.PersistentVolumeClaimLister {
	return m.factory.Core().V1().PersistentVolumeClaims().Lister()
}

func (m *InformerManager) PersistentVolumes() corev1listers.PersistentVolumeLister {
	return m.factory.Core().V1().PersistentVolumes().Lister()
}

func (m *InformerManager) Events() corev1listers.EventLister {
	return m.factory.Core().V1().Events().Lister()
}

func (m *InformerManager) ResourceQuotas() corev1listers.ResourceQuotaLister {
	return m.factory.Core().V1().ResourceQuotas().Lister()
}

func (m *InformerManager) LimitRanges() corev1listers.LimitRangeLister {
	return m.factory.Core().V1().LimitRanges().Lister()
}

func (m *InformerManager) ServiceAccounts() corev1listers.ServiceAccountLister {
	return m.factory.Core().V1().ServiceAccounts().Lister()
}

// Typed lister accessors — Apps

func (m *InformerManager) Deployments() appsv1listers.DeploymentLister {
	return m.factory.Apps().V1().Deployments().Lister()
}

func (m *InformerManager) ReplicaSets() appsv1listers.ReplicaSetLister {
	return m.factory.Apps().V1().ReplicaSets().Lister()
}

func (m *InformerManager) StatefulSets() appsv1listers.StatefulSetLister {
	return m.factory.Apps().V1().StatefulSets().Lister()
}

func (m *InformerManager) DaemonSets() appsv1listers.DaemonSetLister {
	return m.factory.Apps().V1().DaemonSets().Lister()
}

// Typed lister accessors — Batch

func (m *InformerManager) Jobs() batchv1listers.JobLister {
	return m.factory.Batch().V1().Jobs().Lister()
}

func (m *InformerManager) CronJobs() batchv1listers.CronJobLister {
	return m.factory.Batch().V1().CronJobs().Lister()
}

// Typed lister accessors — Autoscaling

func (m *InformerManager) HorizontalPodAutoscalers() autoscalingv2listers.HorizontalPodAutoscalerLister {
	return m.factory.Autoscaling().V2().HorizontalPodAutoscalers().Lister()
}

// Typed lister accessors — Policy

func (m *InformerManager) PodDisruptionBudgets() policyv1listers.PodDisruptionBudgetLister {
	return m.factory.Policy().V1().PodDisruptionBudgets().Lister()
}

// Typed lister accessors — Networking

func (m *InformerManager) Ingresses() networkingv1listers.IngressLister {
	return m.factory.Networking().V1().Ingresses().Lister()
}

func (m *InformerManager) NetworkPolicies() networkingv1listers.NetworkPolicyLister {
	return m.factory.Networking().V1().NetworkPolicies().Lister()
}

// Typed lister accessors — Discovery

func (m *InformerManager) EndpointSlices() discoveryv1listers.EndpointSliceLister {
	return m.factory.Discovery().V1().EndpointSlices().Lister()
}

// Typed lister accessors — RBAC

func (m *InformerManager) Roles() rbacv1listers.RoleLister {
	return m.factory.Rbac().V1().Roles().Lister()
}

func (m *InformerManager) ClusterRoles() rbacv1listers.ClusterRoleLister {
	return m.factory.Rbac().V1().ClusterRoles().Lister()
}

func (m *InformerManager) RoleBindings() rbacv1listers.RoleBindingLister {
	return m.factory.Rbac().V1().RoleBindings().Lister()
}

func (m *InformerManager) ClusterRoleBindings() rbacv1listers.ClusterRoleBindingLister {
	return m.factory.Rbac().V1().ClusterRoleBindings().Lister()
}

// Typed lister accessors — Storage

func (m *InformerManager) StorageClasses() storagev1listers.StorageClassLister {
	return m.factory.Storage().V1().StorageClasses().Lister()
}

func (m *InformerManager) CSIDrivers() storagev1listers.CSIDriverLister {
	return m.factory.Storage().V1().CSIDrivers().Lister()
}

// Typed lister accessors — Admission Registration

func (m *InformerManager) ValidatingWebhookConfigurations() admissionregistrationv1listers.ValidatingWebhookConfigurationLister {
	return m.factory.Admissionregistration().V1().ValidatingWebhookConfigurations().Lister()
}

func (m *InformerManager) MutatingWebhookConfigurations() admissionregistrationv1listers.MutatingWebhookConfigurationLister {
	return m.factory.Admissionregistration().V1().MutatingWebhookConfigurations().Lister()
}

// IsSynced reports whether the named informer cache has completed its initial
// list-and-watch sync. It is non-blocking and cheap — it reads the informer's
// HasSynced func directly rather than waiting. Unknown resource names return
// false (conservative: treats unchecked resources as not-ready).
//
// Recognised resource names (matching InformerManager lister accessor names):
// "pods", "nodes", "deployments", "statefulsets", "daemonsets",
// "poddisruptionbudgets", "persistentvolumeclaims", "storageclasses", "services".
func (m *InformerManager) IsSynced(resource string) bool {
	switch resource {
	case "pods":
		return m.factory.Core().V1().Pods().Informer().HasSynced()
	case "nodes":
		return m.factory.Core().V1().Nodes().Informer().HasSynced()
	case "services":
		return m.factory.Core().V1().Services().Informer().HasSynced()
	case "persistentvolumeclaims":
		return m.factory.Core().V1().PersistentVolumeClaims().Informer().HasSynced()
	case "deployments":
		return m.factory.Apps().V1().Deployments().Informer().HasSynced()
	case "statefulsets":
		return m.factory.Apps().V1().StatefulSets().Informer().HasSynced()
	case "daemonsets":
		return m.factory.Apps().V1().DaemonSets().Informer().HasSynced()
	case "poddisruptionbudgets":
		return m.factory.Policy().V1().PodDisruptionBudgets().Informer().HasSynced()
	case "storageclasses":
		return m.factory.Storage().V1().StorageClasses().Informer().HasSynced()
	default:
		return false
	}
}

// EventCallback is called when an informer observes a resource change.
type EventCallback func(eventType, kind, namespace, name string, obj any)

// RegisterEventHandlers wires up informer event handlers that invoke the
// callback on every add/update/delete. Call BEFORE Start() to avoid missing events.
// Secrets are excluded (not in informer cache).
func (m *InformerManager) RegisterEventHandlers(cb EventCallback) {
	type informerSpec struct {
		kind     string
		informer cache.SharedIndexInformer
	}

	specs := []informerSpec{
		{"pods", m.factory.Core().V1().Pods().Informer()},
		{"services", m.factory.Core().V1().Services().Informer()},
		{"configmaps", m.factory.Core().V1().ConfigMaps().Informer()},
		{"namespaces", m.factory.Core().V1().Namespaces().Informer()},
		{"nodes", m.factory.Core().V1().Nodes().Informer()},
		{"persistentvolumeclaims", m.factory.Core().V1().PersistentVolumeClaims().Informer()},
		{"persistentvolumes", m.factory.Core().V1().PersistentVolumes().Informer()},
		{"events", m.factory.Core().V1().Events().Informer()},
		{"resourcequotas", m.factory.Core().V1().ResourceQuotas().Informer()},
		{"limitranges", m.factory.Core().V1().LimitRanges().Informer()},
		{"serviceaccounts", m.factory.Core().V1().ServiceAccounts().Informer()},
		{"deployments", m.factory.Apps().V1().Deployments().Informer()},
		{"replicasets", m.factory.Apps().V1().ReplicaSets().Informer()},
		{"statefulsets", m.factory.Apps().V1().StatefulSets().Informer()},
		{"daemonsets", m.factory.Apps().V1().DaemonSets().Informer()},
		{"jobs", m.factory.Batch().V1().Jobs().Informer()},
		{"cronjobs", m.factory.Batch().V1().CronJobs().Informer()},
		{"ingresses", m.factory.Networking().V1().Ingresses().Informer()},
		{"networkpolicies", m.factory.Networking().V1().NetworkPolicies().Informer()},
		{"endpointslices", m.factory.Discovery().V1().EndpointSlices().Informer()},
		{"poddisruptionbudgets", m.factory.Policy().V1().PodDisruptionBudgets().Informer()},
		{"horizontalpodautoscalers", m.factory.Autoscaling().V2().HorizontalPodAutoscalers().Informer()},
		{"roles", m.factory.Rbac().V1().Roles().Informer()},
		{"clusterroles", m.factory.Rbac().V1().ClusterRoles().Informer()},
		{"rolebindings", m.factory.Rbac().V1().RoleBindings().Informer()},
		{"clusterrolebindings", m.factory.Rbac().V1().ClusterRoleBindings().Informer()},
		{"storageclasses", m.factory.Storage().V1().StorageClasses().Informer()},
		{"csidrivers", m.factory.Storage().V1().CSIDrivers().Informer()},
		{"validatingwebhookconfigurations", m.factory.Admissionregistration().V1().ValidatingWebhookConfigurations().Informer()},
		{"mutatingwebhookconfigurations", m.factory.Admissionregistration().V1().MutatingWebhookConfigurations().Informer()},
	}

	for _, spec := range specs {
		kind := spec.kind
		handler := cache.ResourceEventHandlerDetailedFuncs{
			AddFunc: func(obj interface{}, isInInitialList bool) {
				if isInInitialList {
					return // suppress initial sync flood
				}
				m.emitEvent(cb, "ADDED", kind, obj)
			},
			UpdateFunc: func(oldObj, newObj interface{}) {
				oldMeta, ok1 := oldObj.(metav1.Object)
				newMeta, ok2 := newObj.(metav1.Object)
				if ok1 && ok2 && oldMeta.GetResourceVersion() == newMeta.GetResourceVersion() {
					return // suppress resync noise
				}
				m.emitEvent(cb, "MODIFIED", kind, newObj)
			},
			DeleteFunc: func(obj interface{}) {
				if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
					obj = d.Obj
				}
				m.emitEvent(cb, "DELETED", kind, obj)
			},
		}
		// This listener already drops same-version updates. Opt out of
		// periodic replay without changing resync for other listeners or
		// suppressing real updates after a watch reconnect or relist.
		if _, err := spec.informer.AddEventHandlerWithResyncPeriod(handler, 0); err != nil {
			m.logger.Error("failed to add event handler", "kind", kind, "error", err)
		}
	}

	m.logger.Info("informer event handlers registered", "kinds", len(specs))
}

// emitEvent deep-copies a k8s object and invokes the callback with its metadata.
// Metadata is read AFTER deep copy to avoid races with the informer cache —
// particularly important for *unstructured.Unstructured where GetNamespace/GetName
// traverse a mutable map[string]interface{}.
func (m *InformerManager) emitEvent(cb EventCallback, eventType, kind string, obj interface{}) {
	// Deep copy first to avoid data races with informer cache
	if copier, ok := obj.(runtime.Object); ok {
		cp := copier.DeepCopyObject()
		// The copy is ours, so stamp it in place: a detail page swaps in the
		// event object and must still render a re-appliable manifest.
		StampTypeMeta(cp)
		obj = cp
	}
	meta, ok := obj.(metav1.Object)
	if !ok {
		m.logger.Warn("event object does not implement metav1.Object", "kind", kind)
		return
	}
	cb(eventType, kind, meta.GetNamespace(), meta.GetName(), obj)
}

// WatchCRD starts a dynamic informer for a CRD resource. Events are deep-copied,
// normalized via the provided normalizer, and emitted through the callback.
// Each GVR gets its own DynamicSharedInformerFactory for independent lifecycle.
// Safe to call at runtime when CRDs are discovered.
func (m *InformerManager) WatchCRD(ctx context.Context, gvr schema.GroupVersionResource, kind string, normalizer CRDNormalizer, cb EventCallback) {
	if ctx.Err() != nil {
		return
	}
	if m.dynClient == nil {
		m.logger.Warn("cannot watch CRD: dynamic client not available", "gvr", gvr.String())
		return
	}

	m.crdMu.Lock()
	if _, exists := m.crdWatches[gvr]; exists {
		m.crdMu.Unlock()
		m.logger.Debug("CRD already being watched", "gvr", gvr.String())
		return
	}

	crdCtx, cancel := context.WithCancel(ctx)
	factory := dynamicinformer.NewDynamicSharedInformerFactory(m.dynClient, defaultResyncPeriod)
	informer := factory.ForResource(gvr).Informer()

	handler := cache.ResourceEventHandlerDetailedFuncs{
		AddFunc: func(obj interface{}, isInInitialList bool) {
			if isInInitialList {
				return
			}
			m.emitCRDEvent(cb, "ADDED", kind, normalizer, obj)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldMeta, ok1 := oldObj.(metav1.Object)
			newMeta, ok2 := newObj.(metav1.Object)
			if ok1 && ok2 && oldMeta.GetResourceVersion() == newMeta.GetResourceVersion() {
				return
			}
			m.emitCRDEvent(cb, "MODIFIED", kind, normalizer, newObj)
		},
		DeleteFunc: func(obj interface{}) {
			if d, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = d.Obj
			}
			m.emitCRDEvent(cb, "DELETED", kind, normalizer, obj)
		},
	}

	if _, err := informer.AddEventHandlerWithResyncPeriod(handler, 0); err != nil {
		cancel()
		m.crdMu.Unlock()
		m.logger.Error("failed to add CRD event handler", "gvr", gvr.String(), "error", err)
		return
	}

	m.crdWatches[gvr] = &crdWatch{factory: factory, cancel: cancel}
	m.crdMu.Unlock()

	factory.Start(crdCtx.Done())

	// Wait for sync in background — don't block the caller
	go func() {
		synced := factory.WaitForCacheSync(crdCtx.Done())
		for r, ok := range synced {
			if !ok {
				m.logger.Warn("CRD informer sync failed", "gvr", r.String())
			}
		}
	}()

	m.logger.Info("CRD watch started", "gvr", gvr.String(), "kind", kind)
}

// StopCRD stops watching a CRD resource and cleans up the informer.
func (m *InformerManager) StopCRD(gvr schema.GroupVersionResource) {
	m.crdMu.Lock()
	w, exists := m.crdWatches[gvr]
	if !exists {
		m.crdMu.Unlock()
		return
	}
	delete(m.crdWatches, gvr)
	m.crdMu.Unlock()

	w.cancel()
	m.logger.Info("CRD watch stopped", "gvr", gvr.String())
}

// emitCRDEvent deep-copies an unstructured object, normalizes it, and emits it.
func (m *InformerManager) emitCRDEvent(cb EventCallback, eventType, kind string, normalizer CRDNormalizer, obj interface{}) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		m.logger.Warn("CRD event object is not *unstructured.Unstructured", "kind", kind)
		return
	}

	// Deep copy to avoid data races with informer cache
	copied := u.DeepCopy()

	normalized, err := normalizer(copied)
	if err != nil {
		m.logger.Warn("CRD normalization failed", "kind", kind, "name", copied.GetName(), "error", err)
		return
	}

	cb(eventType, kind, copied.GetNamespace(), copied.GetName(), normalized)
}
