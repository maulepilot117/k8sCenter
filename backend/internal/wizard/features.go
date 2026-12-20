package wizard

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// Feature gates are not part of API discovery, so the wizards learn what a
// cluster accepts by asking it: server-side dry-run creates, sent as the
// signed-in user, that store nothing. A disabled gate either rejects the
// value (HPA minReplicas 0) or silently drops the field from the returned
// object (HPA tolerance, StatefulSet maxUnavailable).

const (
	featureCacheTTL   = 10 * time.Minute
	featureProbeLimit = 10 * time.Second
	probeNamePrefix   = "kubecenter-feature-probe-"
)

// WizardFeatures says whether the target cluster accepts each optional
// wizard field. nil means the probe could not tell (RBAC, an admission
// webhook, or an unreachable cluster); the UI then leaves the option usable.
type WizardFeatures struct {
	HPAScaleToZero            *bool `json:"hpaScaleToZero"`
	HPATolerance              *bool `json:"hpaTolerance"`
	StatefulSetMaxUnavailable *bool `json:"statefulSetMaxUnavailable"`
}

func (f WizardFeatures) complete() bool {
	return f.HPAScaleToZero != nil && f.HPATolerance != nil && f.StatefulSetMaxUnavailable != nil
}

// FeatureClients resolves a typed client for a cluster as a given identity.
// *k8s.ClusterRouter satisfies it.
type FeatureClients interface {
	ClientForCluster(ctx context.Context, clusterID, username string, groups []string) (kubernetes.Interface, error)
}

type cachedFeatures struct {
	features WizardFeatures
	expires  time.Time
}

// FeatureHandler serves GET /wizards/features?namespace=<ns>.
type FeatureHandler struct {
	Clients FeatureClients
	Logger  *slog.Logger

	mu    sync.Mutex
	cache map[string]cachedFeatures
	now   func() time.Time
}

// Evict drops a cluster's cached answer; wired to ClusterRouter's evict hook
// so a re-registered or upgraded cluster is asked again.
func (h *FeatureHandler) Evict(clusterID string) {
	h.mu.Lock()
	delete(h.cache, clusterID)
	h.mu.Unlock()
}

func (h *FeatureHandler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// HandleFeatures probes the cluster named by X-Cluster-ID. Feature gates are
// cluster-wide, so a complete answer is cached per cluster.
func (h *FeatureHandler) HandleFeatures(w http.ResponseWriter, r *http.Request) {
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}
	ns := r.URL.Query().Get("namespace")
	if !dnsLabelRegex.MatchString(ns) {
		httputil.WriteError(w, http.StatusBadRequest, "namespace must be a valid DNS label", "")
		return
	}
	clusterID := middleware.ClusterIDFromContext(r.Context())

	h.mu.Lock()
	if c, hit := h.cache[clusterID]; hit && h.clock().Before(c.expires) {
		h.mu.Unlock()
		httputil.WriteData(w, c.features)
		return
	}
	h.mu.Unlock()

	client, err := h.Clients.ClientForCluster(r.Context(), clusterID, user.KubernetesUsername, user.KubernetesGroups)
	if err != nil {
		httputil.WriteTargetError(w, err)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), featureProbeLimit)
	defer cancel()
	f := ProbeWizardFeatures(ctx, client, ns)

	if f.complete() {
		h.mu.Lock()
		if h.cache == nil {
			h.cache = map[string]cachedFeatures{}
		}
		h.cache[clusterID] = cachedFeatures{features: f, expires: h.clock().Add(featureCacheTTL)}
		h.mu.Unlock()
	} else if h.Logger != nil {
		h.Logger.Debug("wizard feature probe incomplete", "cluster", clusterID, "namespace", ns)
	}
	httputil.WriteData(w, f)
}

var dryRunAll = metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}

// ProbeWizardFeatures runs the three dry-run creates in namespace ns.
func ProbeWizardFeatures(ctx context.Context, client kubernetes.Interface, ns string) WizardFeatures {
	return WizardFeatures{
		HPAScaleToZero:            probeScaleToZero(ctx, client, ns),
		HPATolerance:              probeTolerance(ctx, client, ns),
		StatefulSetMaxUnavailable: probeMaxUnavailable(ctx, client, ns),
	}
}

func probeHPA(ns string, minReplicas int32) *autoscalingv2.HorizontalPodAutoscaler {
	return &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{GenerateName: probeNamePrefix, Namespace: ns},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: probeNamePrefix + "target"},
			MinReplicas:    &minReplicas,
			MaxReplicas:    2,
		},
	}
}

func probeScaleToZero(ctx context.Context, client kubernetes.Interface, ns string) *bool {
	hpa := probeHPA(ns, 0)
	hpa.Spec.Metrics = []autoscalingv2.MetricSpec{{
		Type: autoscalingv2.ExternalMetricSourceType,
		External: &autoscalingv2.ExternalMetricSource{
			Metric: autoscalingv2.MetricIdentifier{Name: "kubecenter_probe"},
			Target: autoscalingv2.MetricTarget{Type: autoscalingv2.ValueMetricType, Value: resource.NewQuantity(1, resource.DecimalSI)},
		},
	}}
	_, err := client.AutoscalingV2().HorizontalPodAutoscalers(ns).Create(ctx, hpa, dryRunAll)
	switch {
	case err == nil:
		return boolPtr(true)
	case invalidField(err, "spec.minReplicas"):
		return boolPtr(false)
	default:
		return nil
	}
}

func probeTolerance(ctx context.Context, client kubernetes.Interface, ns string) *bool {
	hpa := probeHPA(ns, 1)
	hpa.Spec.Metrics = []autoscalingv2.MetricSpec{{
		Type: autoscalingv2.ResourceMetricSourceType,
		Resource: &autoscalingv2.ResourceMetricSource{
			Name:   corev1.ResourceCPU,
			Target: autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: int32Ptr(80)},
		},
	}}
	hpa.Spec.Behavior = &autoscalingv2.HorizontalPodAutoscalerBehavior{
		ScaleUp: &autoscalingv2.HPAScalingRules{Tolerance: resource.NewMilliQuantity(50, resource.DecimalSI)},
	}
	got, err := client.AutoscalingV2().HorizontalPodAutoscalers(ns).Create(ctx, hpa, dryRunAll)
	if err != nil {
		return nil
	}
	b := got.Spec.Behavior
	return boolPtr(b != nil && b.ScaleUp != nil && b.ScaleUp.Tolerance != nil)
}

func probeMaxUnavailable(ctx context.Context, client kubernetes.Interface, ns string) *bool {
	labels := map[string]string{"app.kubernetes.io/name": probeNamePrefix + "sts"}
	mu := intstr.FromInt32(1)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{GenerateName: probeNamePrefix, Namespace: ns},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: probeNamePrefix + "sts",
			Replicas:    int32Ptr(0),
			Selector:    &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "probe", Image: "registry.k8s.io/pause:3.10"}}},
			},
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type:          appsv1.RollingUpdateStatefulSetStrategyType,
				RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{MaxUnavailable: &mu},
			},
		},
	}
	got, err := client.AppsV1().StatefulSets(ns).Create(ctx, sts, dryRunAll)
	if err != nil {
		return nil
	}
	ru := got.Spec.UpdateStrategy.RollingUpdate
	return boolPtr(ru != nil && ru.MaxUnavailable != nil)
}

// invalidField reports whether err is a 422 naming field among its causes.
func invalidField(err error, field string) bool {
	var status apierrors.APIStatus
	if !apierrors.IsInvalid(err) || !errors.As(err, &status) {
		return false
	}
	d := status.Status().Details
	if d == nil {
		return false
	}
	for _, c := range d.Causes {
		if c.Field == field {
			return true
		}
	}
	return false
}

func boolPtr(b bool) *bool    { return &b }
func int32Ptr(v int32) *int32 { return &v }
