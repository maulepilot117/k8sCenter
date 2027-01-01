package policy

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
)

const recheckInterval = 5 * time.Minute

// PolicyChangeCallback is called when engine availability changes.
type PolicyChangeCallback func(kyvernoAvailable, gatekeeperAvailable bool)

// PolicyDiscoverer probes the cluster for Kyverno and OPA/Gatekeeper policy
// engines and maintains cached discovery state.
type PolicyDiscoverer struct {
	k8sClient    *k8s.ClientFactory
	crdDiscovery *k8s.CRDDiscovery
	logger       *slog.Logger

	mu             sync.RWMutex
	status         *EngineStatus
	gatekeeperCRDs []*k8s.CRDInfo
	onChange       PolicyChangeCallback
	hasDiscovered  bool // true once a probe has told which engines are installed
}

// NewDiscoverer creates a new policy engine discoverer.
func NewDiscoverer(k8sClient *k8s.ClientFactory, crdDiscovery *k8s.CRDDiscovery, logger *slog.Logger) *PolicyDiscoverer {
	return &PolicyDiscoverer{
		k8sClient:    k8sClient,
		crdDiscovery: crdDiscovery,
		logger:       logger,
		status: &EngineStatus{
			LastChecked: time.Now().UTC().Format(time.RFC3339),
		},
	}
}

// SetOnChange registers a callback invoked when engine availability changes.
func (d *PolicyDiscoverer) SetOnChange(cb PolicyChangeCallback) {
	d.mu.Lock()
	d.onChange = cb
	d.mu.Unlock()
}

// Status returns a copy of the cached engine status.
func (d *PolicyDiscoverer) Status() EngineStatus {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return *d.status
}

// known reports whether a probe has told which engines are installed. Until
// then Status names none, which is not the same as none being installed.
func (d *PolicyDiscoverer) known() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.hasDiscovered
}

// GatekeeperConstraintCRDs returns the cached constraint CRDs for Gatekeeper.
func (d *PolicyDiscoverer) GatekeeperConstraintCRDs() []*k8s.CRDInfo {
	d.mu.RLock()
	defer d.mu.RUnlock()

	out := make([]*k8s.CRDInfo, len(d.gatekeeperCRDs))
	copy(out, d.gatekeeperCRDs)
	return out
}

// RunDiscoveryLoop runs discovery immediately, then every recheckInterval.
func (d *PolicyDiscoverer) RunDiscoveryLoop(ctx context.Context) {
	recoverutil.Tick(ctx, d.logger, "policy discovery", d.Discover)

	ticker := time.NewTicker(recheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recoverutil.Tick(ctx, d.logger, "policy discovery", d.Discover)
		}
	}
}

// serves reports whether the cluster serves any of gvrs. NotFound means a group
// is not installed; any other failure is an error, unless another gvr is served.
func serves(disco discovery.DiscoveryInterface, gvrs ...schema.GroupVersionResource) (bool, error) {
	var failed error
	for _, gvr := range gvrs {
		res, err := disco.ServerResourcesForGroupVersion(gvr.GroupVersion().String())
		switch {
		case err == nil && k8s.ServesGVR([]*metav1.APIResourceList{res}, gvr):
			return true, nil
		case err != nil && !apierrors.IsNotFound(err):
			failed = err
		}
	}
	return false, failed
}

// Discover probes the local cluster for policy engines and updates cached
// state. A probe that gets no answer keeps the last known state: reading it as
// "not installed" would score the cluster as fully compliant. A remote
// cluster's engines are read per request, as the requesting identity, by
// Handler.remoteDiscovery.
func (d *PolicyDiscoverer) Discover(ctx context.Context) {
	now := time.Now().UTC().Format(time.RFC3339)
	// nolint:cluster-routing local path: the Discoverer only ever probes the local cluster; remote status comes from Handler.remoteDiscovery.
	disco := d.k8sClient.DiscoveryClient()

	var kyvernoDetail *EngineDetail
	var gatekeeperDetail *EngineDetail
	var constraintCRDs []*k8s.CRDInfo

	// Kyverno is installed when either generation of its policies is served.
	kyverno, kyvernoErr := serves(disco, KyvernoClusterPolicyGVR, KyvernoValidatingPolicyGVR)
	gatekeeper, gatekeeperErr := serves(disco, schema.GroupVersionResource{
		Group: "templates.gatekeeper.sh", Version: "v1", Resource: "constrainttemplates",
	})
	if err := errors.Join(kyvernoErr, gatekeeperErr); err != nil {
		d.logger.Warn("policy engine discovery failed, keeping the last known engines", "error", err)
		return
	}
	if kyverno {
		kyvernoDetail = &EngineDetail{Available: true}
	}
	if gatekeeper {
		gatekeeperDetail = &EngineDetail{Available: true}
	}

	// Discover each engine's namespace from its webhook configs.
	if kyvernoDetail != nil || gatekeeperDetail != nil {
		// nolint:cluster-routing local path: the Discoverer only ever probes the local cluster; remote webhooks are read as the user by Handler.remoteDiscovery.
		cs := d.k8sClient.BaseClientset()
		detectWebhooks(ctx, cs, kyvernoDetail, gatekeeperDetail)
	}

	// For Gatekeeper: filter constraint CRDs from CRDDiscovery
	if gatekeeperDetail != nil && d.crdDiscovery != nil {
		allCRDs := d.crdDiscovery.ListCRDs()
		for group, crds := range allCRDs {
			if strings.HasSuffix(group, "constraints.gatekeeper.sh") || group == "constraints.gatekeeper.sh" {
				constraintCRDs = append(constraintCRDs, crds...)
			}
		}
	}

	detected := detectedFrom(kyvernoDetail, gatekeeperDetail)

	status := &EngineStatus{
		Detected:    detected,
		Kyverno:     kyvernoDetail,
		Gatekeeper:  gatekeeperDetail,
		LastChecked: now,
	}

	newKyverno := kyvernoDetail != nil
	newGatekeeper := gatekeeperDetail != nil

	d.mu.Lock()
	prevKyverno := d.status.Kyverno != nil && d.status.Kyverno.Available
	prevGatekeeper := d.status.Gatekeeper != nil && d.status.Gatekeeper.Available
	firstRun := !d.hasDiscovered
	d.hasDiscovered = true
	d.status = status
	d.gatekeeperCRDs = constraintCRDs
	cb := d.onChange
	d.mu.Unlock()

	d.logger.Info("policy engine discovery complete",
		"detected", detected,
		"kyvernoAvailable", newKyverno,
		"gatekeeperAvailable", newGatekeeper,
		"constraintCRDs", len(constraintCRDs),
	)

	// Fire callback only on state transitions or the first discovery run.
	if cb != nil && (firstRun || prevKyverno != newKyverno || prevGatekeeper != newGatekeeper) {
		cb(newKyverno, newGatekeeper)
	}
}

// detectedFrom names the engines that are installed, given each engine's
// detail (nil when it is not installed).
func detectedFrom(kyverno, gatekeeper *EngineDetail) Engine {
	switch {
	case kyverno != nil && gatekeeper != nil:
		return EngineBoth
	case kyverno != nil:
		return EngineKyverno
	case gatekeeper != nil:
		return EngineGatekeeper
	}
	return EngineNone
}

// detectWebhooks reads each collection once for this client's identity. An
// unreadable collection contributes nothing. Validating webhooks take precedence
// over mutating ones when choosing the first nonempty service namespace.
func detectWebhooks(ctx context.Context, cs kubernetes.Interface, kyverno, gatekeeper *EngineDetail) {
	add := func(name string, count int, namespace string) {
		name = strings.ToLower(name)
		if kyverno != nil && strings.Contains(name, "kyverno") {
			kyverno.Webhooks += count
			if kyverno.Namespace == "" {
				kyverno.Namespace = namespace
			}
		}
		if gatekeeper != nil && strings.Contains(name, "gatekeeper") {
			gatekeeper.Webhooks += count
			if gatekeeper.Namespace == "" {
				gatekeeper.Namespace = namespace
			}
		}
	}
	admission := cs.AdmissionregistrationV1()
	if list, err := admission.ValidatingWebhookConfigurations().List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			cfg := &list.Items[i]
			var ns string
			for j := range cfg.Webhooks {
				if svc := cfg.Webhooks[j].ClientConfig.Service; svc != nil && svc.Namespace != "" {
					ns = svc.Namespace
					break
				}
			}
			add(cfg.Name, len(cfg.Webhooks), ns)
		}
	}
	if list, err := admission.MutatingWebhookConfigurations().List(ctx, metav1.ListOptions{}); err == nil {
		for i := range list.Items {
			cfg := &list.Items[i]
			var ns string
			for j := range cfg.Webhooks {
				if svc := cfg.Webhooks[j].ClientConfig.Service; svc != nil && svc.Namespace != "" {
					ns = svc.Namespace
					break
				}
			}
			add(cfg.Name, len(cfg.Webhooks), ns)
		}
	}
}
