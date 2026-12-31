package k8s

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// PodTableRow is the pod-v1 allowlist shared by list and watch. Preserve
// container cardinality for the Ready column without exposing container
// configuration. Details and YAML always go through a separate get check.
func PodTableRow(p *corev1.Pod) any {
	if p == nil {
		return nil
	}
	type containerStatus struct {
		Ready        bool  `json:"ready"`
		RestartCount int32 `json:"restartCount"`
	}
	type owner struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	}
	var row struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name              string      `json:"name"`
			Namespace         string      `json:"namespace"`
			UID               types.UID   `json:"uid"`
			ResourceVersion   string      `json:"resourceVersion,omitempty"`
			CreationTimestamp metav1.Time `json:"creationTimestamp"`
			OwnerReferences   []owner     `json:"ownerReferences,omitempty"`
		} `json:"metadata"`
		Spec struct {
			NodeName   string     `json:"nodeName,omitempty"`
			Containers []struct{} `json:"containers"`
		} `json:"spec"`
		Status struct {
			Phase             corev1.PodPhase   `json:"phase,omitempty"`
			ContainerStatuses []containerStatus `json:"containerStatuses,omitempty"`
		} `json:"status"`
	}
	row.Kind = "Pod"
	row.Metadata.Name = p.Name
	row.Metadata.Namespace = p.Namespace
	row.Metadata.UID = p.UID
	row.Metadata.ResourceVersion = p.ResourceVersion
	row.Metadata.CreationTimestamp = p.CreationTimestamp
	// The delete confirmation names the first controller when present.
	if len(p.OwnerReferences) > 0 {
		ref := p.OwnerReferences[0]
		row.Metadata.OwnerReferences = []owner{{Kind: ref.Kind, Name: ref.Name}}
	}
	row.Spec.NodeName = p.Spec.NodeName
	row.Spec.Containers = make([]struct{}, len(p.Spec.Containers))
	row.Status.Phase = p.Status.Phase
	row.Status.ContainerStatuses = make([]containerStatus, len(p.Status.ContainerStatuses))
	for i := range p.Status.ContainerStatuses {
		s := &p.Status.ContainerStatuses[i]
		row.Status.ContainerStatuses[i] = containerStatus{Ready: s.Ready, RestartCount: s.RestartCount}
	}
	return row
}
