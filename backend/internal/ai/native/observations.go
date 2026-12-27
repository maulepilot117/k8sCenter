package native

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
)

// Only the most recent matching event summary is eligible. Do not follow
// continuation tokens, copy Messages, or infer health from an empty list.
func eventSource(ctx context.Context, dyn dynamic.Interface, root *unstructured.Unstructured, src ai.Source) (ai.Source, error) {
	const limit = 32
	items, err := dyn.Resource(corev1.SchemeGroupVersion.WithResource("events")).Namespace(root.GetNamespace()).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("involvedObject.uid", string(root.GetUID())).String(), Limit: limit})
	// An unavailable optional summary only attests to the pinned root GET.
	// Return through the normal root and authorization rechecks in source.
	if src.Scope.AccessID != "" && ctx.Err() == nil && optionalEventError(err) {
		src.Complete = false
		return src, nil
	}
	if err != nil || items == nil || len(items.Items) > limit {
		return ai.Source{}, contract.ErrDispatchUnavailable
	}
	var latest time.Time
	var selected corev1.Event
	for i := range items.Items {
		item := &items.Items[i]
		var e corev1.Event
		if item.GetNamespace() != root.GetNamespace() || runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &e) != nil {
			continue
		}
		ref := e.InvolvedObject
		if ref.UID != root.GetUID() || ref.Name != root.GetName() || ref.Namespace != root.GetNamespace() || ref.APIVersion != root.GetAPIVersion() || ref.Kind != root.GetKind() {
			continue
		}
		stamp := e.LastTimestamp.Time
		if stamp.IsZero() {
			stamp = e.EventTime.Time
		}
		if e.Series != nil {
			stamp = e.Series.LastObservedTime.Time
			e.Count = e.Series.Count
		}
		if stamp.IsZero() {
			stamp = e.CreationTimestamp.Time
		}
		if stamp.IsZero() || stamp.Before(src.Scope.Since) || stamp.After(time.Now()) || (!src.Scope.Until.IsZero() && stamp.After(src.Scope.Until)) {
			continue
		}
		if stamp.After(latest) {
			latest, selected = stamp, e
		}
	}
	if latest.IsZero() {
		if src.Scope.AccessID != "" {
			src.Complete = false
			return src, nil
		}
		return ai.Source{}, contract.ErrDispatchUnavailable
	}
	src.Verb = "list"
	src.Truncated = items.GetContinue() != ""
	src.Complete = !src.Truncated
	if src.Scope.AccessID != "" {
		if selected.Kind != "Event" || selected.APIVersion != "v1" || len(validation.IsDNS1123Subdomain(selected.Name)) != 0 || len(validation.IsDNS1123Subdomain(string(selected.UID))) != 0 || (selected.Type != "Normal" && selected.Type != "Warning") {
			return ai.Source{}, contract.ErrDispatchUnavailable
		}
		// Event reasons are free-form even when they look like identifiers.
		switch selected.Reason {
		case "BackOff", "Failed", "FailedCreate", "FailedDelete", "FailedMount", "FailedScheduling", "FailedAttachVolume", "Unhealthy", "Killing", "Created", "Started", "Pulling", "Pulled", "Scheduled", "ScalingReplicaSet", "SuccessfulCreate", "SuccessfulDelete":
		default:
			selected.Reason = "Other"
		}
		src.ReadPins = append(src.ReadPins, contract.ReadPin{Target: "core/v1/events/" + selected.Namespace + "/" + selected.Name + "/" + string(selected.UID), Verb: "list"})
	}
	src.ObservedAt = latest
	src.Raw, err = json.Marshal(map[string]any{"target": src.Target, "type": selected.Type, "reason": selected.Reason, "count": max(selected.Count, 1)})
	return src, err
}

// Loss of authentication is fatal even when the event summary is optional.
func optionalEventError(err error) bool {
	if err == nil || apierrors.IsUnauthorized(err) || errors.Is(err, context.Canceled) {
		return false
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		code := status.Status().Code
		if code == http.StatusUnauthorized {
			return false
		}
		return apierrors.IsForbidden(err) || apierrors.IsTooManyRequests(err) ||
			apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
			code == http.StatusRequestTimeout || code >= 500 && code < 600
	}
	var transport net.Error
	return errors.As(err, &transport) && transport.Timeout()
}

// A rollout is conclusive only for the observed deployment generation.
func rolloutSource(root *unstructured.Unstructured, src ai.Source) (ai.Source, error) {
	var dep appsv1.Deployment
	if root.GetKind() != "Deployment" || runtime.DefaultUnstructuredConverter.FromUnstructured(root.Object, &dep) != nil {
		return ai.Source{}, contract.ErrDispatchUnavailable
	}
	state := "unknown"
	s := dep.Status
	if dep.Generation > 0 && s.ObservedGeneration == dep.Generation && !dep.Spec.Paused && dep.Spec.Replicas != nil {
		want := *dep.Spec.Replicas
		if s.UpdatedReplicas == want && s.AvailableReplicas == want && s.Replicas == want {
			state = "pass"
		}
		for _, c := range s.Conditions {
			if (c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded") ||
				(c.Type == appsv1.DeploymentReplicaFailure && c.Status == corev1.ConditionTrue) {
				state = "fail"
			}
		}
	}
	src.Complete = state != "unknown"
	raw, err := json.Marshal(map[string]any{"target": src.Target, "name": "rollout", "status": state})
	src.Raw = raw
	return src, err
}
