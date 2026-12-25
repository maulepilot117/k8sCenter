package change

import (
	"encoding/json"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	kjson "sigs.k8s.io/json"
)

const workloadLabel = "app.kubernetes.io/name"

// These structs describe the entire supported write surface. Do not decode
// into the full Kubernetes spec and try to enumerate dangerous fields. New
// API fields and webhook additions must be rejected until reviewed.
type previewDeployment struct {
	Replicas int32 `json:"replicas"`
	Selector struct {
		MatchLabels map[string]string `json:"matchLabels"`
	} `json:"selector"`
	Template struct {
		Metadata struct {
			Labels            map[string]string `json:"labels"`
			CreationTimestamp *string           `json:"creationTimestamp"`
		} `json:"metadata"`
		Spec previewPod `json:"spec"`
	} `json:"template"`
	RevisionHistoryLimit    *int32 `json:"revisionHistoryLimit"`
	ProgressDeadlineSeconds *int32 `json:"progressDeadlineSeconds"`
	Strategy                struct {
		Type          string `json:"type"`
		RollingUpdate struct {
			MaxSurge       string `json:"maxSurge"`
			MaxUnavailable string `json:"maxUnavailable"`
		} `json:"rollingUpdate"`
	} `json:"strategy"`
}

type previewPod struct {
	Account                       string             `json:"serviceAccountName"`
	LegacyAccount                 string             `json:"serviceAccount"`
	Automount                     *bool              `json:"automountServiceAccountToken"`
	Containers                    []previewContainer `json:"containers"`
	RestartPolicy                 string             `json:"restartPolicy"`
	DNSPolicy                     string             `json:"dnsPolicy"`
	SchedulerName                 string             `json:"schedulerName"`
	TerminationGracePeriodSeconds *int64             `json:"terminationGracePeriodSeconds"`
	Security                      struct {
		RunAsNonRoot *bool `json:"runAsNonRoot"`
		Seccomp      struct {
			Type string `json:"type"`
		} `json:"seccompProfile"`
	} `json:"securityContext"`
}

type previewContainer struct {
	Name                     string `json:"name"`
	Image                    string `json:"image"`
	ImagePullPolicy          string `json:"imagePullPolicy"`
	TerminationMessagePath   string `json:"terminationMessagePath"`
	TerminationMessagePolicy string `json:"terminationMessagePolicy"`
	Ports                    []struct {
		Port     int32  `json:"containerPort"`
		Name     string `json:"name"`
		Protocol string `json:"protocol"`
	} `json:"ports"`
	Resources struct {
		Requests map[string]json.RawMessage `json:"requests"`
		Limits   map[string]json.RawMessage `json:"limits"`
	} `json:"resources"`
	Security struct {
		Privileged             bool  `json:"privileged"`
		Escalate               *bool `json:"allowPrivilegeEscalation"`
		RunAsNonRoot           *bool `json:"runAsNonRoot"`
		ReadOnlyRootFilesystem *bool `json:"readOnlyRootFilesystem"`
		Capabilities           struct {
			Drop []string `json:"drop"`
		} `json:"capabilities"`
		Seccomp struct {
			Type string `json:"type"`
		} `json:"seccompProfile"`
	} `json:"securityContext"`
}

type previewService struct {
	Type     string            `json:"type"`
	Selector map[string]string `json:"selector"`
	Ports    []struct {
		Name       string `json:"name"`
		Protocol   string `json:"protocol"`
		Port       int32  `json:"port"`
		TargetPort *int32 `json:"targetPort"`
	} `json:"ports"`
	ClusterIP             string   `json:"clusterIP"`
	ClusterIPs            []string `json:"clusterIPs"`
	IPFamilies            []string `json:"ipFamilies"`
	IPFamilyPolicy        string   `json:"ipFamilyPolicy"`
	InternalTrafficPolicy string   `json:"internalTrafficPolicy"`
	SessionAffinity       string   `json:"sessionAffinity"`
}

// Use case-sensitive JSON tags. An alias accepted only by a permissive
// decoder must not make a missing required field appear present.
func decodeWorkload(obj *unstructured.Unstructured, spec any) bool {
	raw, err := json.Marshal(obj.Object["spec"])
	if err != nil {
		return false
	}
	unknown, err := kjson.UnmarshalStrict(raw, spec)
	return err == nil && len(unknown) == 0
}

func validateWorkload(c contract.WorkloadConstraints, obj *unstructured.Unstructured, admitted bool) error {
	if obj == nil || !ai.ValidWorkloadConstraints(c) || obj.GetNamespace() != c.Namespace || obj.GetName() == "" {
		return ErrInvalid
	}
	selector := map[string]string{workloadLabel: c.Deployment}
	if !checkMetadata(obj, selector, admitted) {
		return ErrInvalid
	}
	switch {
	case obj.GetAPIVersion() == "apps/v1" && obj.GetKind() == "Deployment" && obj.GetName() == c.Deployment:
		var spec previewDeployment
		if decodeWorkload(obj, &spec) && checkDeployment(c, spec, selector, admitted) {
			return nil
		}
	case obj.GetAPIVersion() == "v1" && obj.GetKind() == "Service" && obj.GetName() == c.Service:
		var spec previewService
		if decodeWorkload(obj, &spec) && checkService(c, spec, selector, admitted) {
			return nil
		}
	}
	return ErrInvalid
}

func checkMetadata(obj *unstructured.Unstructured, selector map[string]string, admitted bool) bool {
	for key := range obj.Object {
		if key != "apiVersion" && key != "kind" && key != "metadata" && key != "spec" && !(admitted && key == "status") {
			return false
		}
	}
	metadata, ok := obj.Object["metadata"].(map[string]any)
	if !ok {
		return false
	}
	for key := range metadata {
		switch key {
		case "name", "namespace":
		case "labels":
			labels, _, err := unstructured.NestedStringMap(metadata, key)
			if err != nil || !maps.Equal(labels, selector) {
				return false
			}
		case "uid", "resourceVersion", "generation", "creationTimestamp", "managedFields":
			if !admitted {
				return false
			}
		case "annotations":
			annotations, _, err := unstructured.NestedStringMap(metadata, key)
			if !admitted || obj.GetKind() != "Deployment" || err != nil || len(annotations) != 1 {
				return false
			}
			if _, err := strconv.ParseUint(annotations["deployment.kubernetes.io/revision"], 10, 64); err != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func checkDeployment(c contract.WorkloadConstraints, d previewDeployment, selector map[string]string, admitted bool) bool {
	if d.Replicas < 1 || d.Replicas > c.MaxReplicas || !maps.Equal(d.Selector.MatchLabels, selector) ||
		!maps.Equal(d.Template.Metadata.Labels, selector) || d.Template.Metadata.CreationTimestamp != nil {
		return false
	}
	rolling := d.Strategy.RollingUpdate
	if d.RevisionHistoryLimit != nil && *d.RevisionHistoryLimit != 10 ||
		d.ProgressDeadlineSeconds != nil && *d.ProgressDeadlineSeconds != 600 ||
		d.Strategy.Type != "" && d.Strategy.Type != "RollingUpdate" ||
		rolling.MaxSurge != "" && rolling.MaxSurge != "25%" ||
		rolling.MaxUnavailable != "" && rolling.MaxUnavailable != "25%" {
		return false
	}

	pod := d.Template.Spec
	if pod.Account != c.ServiceAccount || pod.LegacyAccount != "" && (!admitted || pod.LegacyAccount != pod.Account) ||
		pod.Automount == nil || *pod.Automount || len(pod.Containers) != 1 ||
		pod.RestartPolicy != "" && pod.RestartPolicy != "Always" ||
		pod.DNSPolicy != "" && pod.DNSPolicy != "ClusterFirst" ||
		pod.SchedulerName != "" && pod.SchedulerName != "default-scheduler" ||
		pod.TerminationGracePeriodSeconds != nil && *pod.TerminationGracePeriodSeconds != 30 ||
		pod.Security.RunAsNonRoot != nil && !*pod.Security.RunAsNonRoot ||
		pod.Security.Seccomp.Type != "" && pod.Security.Seccomp.Type != "RuntimeDefault" {
		return false
	}
	return checkContainer(c, pod.Containers[0])
}

func checkContainer(c contract.WorkloadConstraints, ctr previewContainer) bool {
	security := ctr.Security
	if len(validation.IsDNS1123Label(ctr.Name)) != 0 || !slices.Contains(c.Images, ctr.Image) ||
		ctr.ImagePullPolicy != "" && ctr.ImagePullPolicy != "IfNotPresent" && ctr.ImagePullPolicy != "Always" ||
		ctr.TerminationMessagePath != "" && ctr.TerminationMessagePath != "/dev/termination-log" ||
		ctr.TerminationMessagePolicy != "" && ctr.TerminationMessagePolicy != "File" ||
		security.Privileged || security.Escalate != nil && *security.Escalate ||
		security.RunAsNonRoot != nil && !*security.RunAsNonRoot ||
		security.ReadOnlyRootFilesystem != nil && !*security.ReadOnlyRootFilesystem ||
		security.Seccomp.Type != "" && security.Seccomp.Type != "RuntimeDefault" ||
		security.Capabilities.Drop != nil && !slices.Equal(security.Capabilities.Drop, []string{"ALL"}) {
		return false
	}
	ports, names := map[int32]bool{}, map[string]bool{}
	for _, p := range ctr.Ports {
		if !slices.Contains(c.Ports, p.Port) || ports[p.Port] || p.Protocol != "" && p.Protocol != "TCP" ||
			p.Name != "" && (names[p.Name] || len(validation.IsValidPortName(p.Name)) != 0) {
			return false
		}
		ports[p.Port], names[p.Name] = true, true
	}
	return checkResources(c, ctr.Resources.Requests, ctr.Resources.Limits)
}

// Bound parsing work and avoid exponent expansion on untrusted quantities.
// Compare exact quantities before converting to any fixed-width integer.
var workloadQuantity = regexp.MustCompile(`^"?[0-9]{1,19}(\.[0-9]{1,3})?(m|[kMGTPE]|[KMGTPE]i)?"?$`)

func checkResources(c contract.WorkloadConstraints, requests, limits map[string]json.RawMessage) bool {
	if len(requests) != 2 || len(limits) != 2 {
		return false
	}
	for key, maxValue := range map[string]*resource.Quantity{
		"cpu":    resource.NewMilliQuantity(c.MaxCPUMillis, resource.DecimalSI),
		"memory": resource.NewQuantity(c.MaxMemoryBytes, resource.BinarySI),
	} {
		if !workloadQuantity.Match(requests[key]) || !workloadQuantity.Match(limits[key]) {
			return false
		}
		var request, limit resource.Quantity
		if request.UnmarshalJSON(requests[key]) != nil || limit.UnmarshalJSON(limits[key]) != nil ||
			request.Sign() <= 0 || request.Cmp(limit) > 0 || limit.Cmp(*maxValue) > 0 {
			return false
		}
		scale := resource.Scale(0) // whole bytes
		if key == "cpu" {
			scale = resource.Milli
		}
		if _, exact := request.AsScale(scale); !exact {
			return false
		}
		if _, exact := limit.AsScale(scale); !exact {
			return false
		}
	}
	return true
}

func checkService(c contract.WorkloadConstraints, s previewService, selector map[string]string, admitted bool) bool {
	if s.Type != "ClusterIP" || !maps.Equal(s.Selector, selector) || len(s.Ports) == 0 ||
		s.SessionAffinity != "" && s.SessionAffinity != "None" ||
		s.InternalTrafficPolicy != "" && s.InternalTrafficPolicy != "Cluster" {
		return false
	}
	if !admitted && (s.ClusterIP != "" || s.ClusterIPs != nil || s.IPFamilies != nil || s.IPFamilyPolicy != "") {
		return false
	}
	if s.ClusterIP != "" {
		if _, err := netip.ParseAddr(s.ClusterIP); err != nil {
			return false
		}
	}
	if len(s.ClusterIPs) > 2 || len(s.IPFamilies) > 2 || len(s.ClusterIPs) > 0 && s.ClusterIPs[0] != s.ClusterIP ||
		s.IPFamilyPolicy != "" && s.IPFamilyPolicy != "SingleStack" && s.IPFamilyPolicy != "PreferDualStack" && s.IPFamilyPolicy != "RequireDualStack" {
		return false
	}
	for _, ip := range s.ClusterIPs {
		if _, err := netip.ParseAddr(ip); err != nil {
			return false
		}
	}
	for _, family := range s.IPFamilies {
		if family != "IPv4" && family != "IPv6" {
			return false
		}
	}
	ports, names := map[int32]bool{}, map[string]bool{}
	for _, p := range s.Ports {
		if !slices.Contains(c.Ports, p.Port) || ports[p.Port] || p.Protocol != "" && p.Protocol != "TCP" ||
			p.TargetPort != nil && !slices.Contains(c.Ports, *p.TargetPort) ||
			len(s.Ports) > 1 && p.Name == "" ||
			p.Name != "" && (names[p.Name] || len(validation.IsDNS1123Label(p.Name)) != 0) {
			return false
		}
		ports[p.Port], names[p.Name] = true, true
	}
	return true
}

// Both inputs have already passed validateWorkload against the same grant,
// which fixes their namespace and selector. Also check the actual TCP targets.
func validatePair(dep, svc *unstructured.Unstructured) error {
	if dep == nil || dep.GetKind() != "Deployment" {
		return ErrInvalid
	}
	if svc == nil {
		return nil
	}
	var d previewDeployment
	var s previewService
	if svc.GetKind() != "Service" || svc.GetNamespace() != dep.GetNamespace() ||
		!decodeWorkload(dep, &d) || !decodeWorkload(svc, &s) || len(d.Template.Spec.Containers) != 1 ||
		!maps.Equal(d.Selector.MatchLabels, s.Selector) {
		return ErrInvalid
	}
	for _, p := range s.Ports {
		target := p.Port
		if p.TargetPort != nil {
			target = *p.TargetPort
		}
		found := false
		for _, cp := range d.Template.Spec.Containers[0].Ports {
			if cp.Port == target {
				found = true
				break
			}
		}
		if !found {
			return ErrInvalid
		}
	}
	return nil
}

// Both objects passed validateWorkload. Every supported hardening field
// has only one permitted non-default value. Ensure full-object replacement
// or admission does not silently revert any of those choices to a default.
func preservesSecurity(before, after *unstructured.Unstructured) bool {
	if before == nil || after == nil || before.GetKind() != after.GetKind() {
		return false
	}
	if before.GetKind() == "Service" {
		return true
	}
	var old, next previewDeployment
	if !decodeWorkload(before, &old) || !decodeWorkload(after, &next) {
		return false
	}
	a, b := old.Template.Spec, next.Template.Spec
	if len(a.Containers) != 1 || len(b.Containers) != 1 ||
		a.Security.RunAsNonRoot != nil && b.Security.RunAsNonRoot == nil ||
		a.Security.Seccomp.Type != "" && b.Security.Seccomp.Type == "" {
		return false
	}
	from, to := a.Containers[0].Security, b.Containers[0].Security
	return (from.Escalate == nil || to.Escalate != nil) &&
		(from.RunAsNonRoot == nil || to.RunAsNonRoot != nil) &&
		(from.ReadOnlyRootFilesystem == nil || to.ReadOnlyRootFilesystem != nil) &&
		(from.Seccomp.Type == "" || to.Seccomp.Type != "") &&
		(from.Capabilities.Drop == nil || to.Capabilities.Drop != nil)
}
