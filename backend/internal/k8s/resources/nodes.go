package resources

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/pkg/api"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const (
	kindNode            = "nodes"
	defaultDrainTimeout = 5 * time.Minute
	maxDrainTimeout     = 30 * time.Minute
)

// evictRetryInterval is how long a drain waits before retrying an eviction a
// PodDisruptionBudget refused (HTTP 429). A variable so tests can shorten it.
var evictRetryInterval = 5 * time.Second

// HandleCordonNode handles POST /api/v1/resources/nodes/:name/cordon
func (h *Handler) HandleCordonNode(w http.ResponseWriter, r *http.Request) {
	h.setNodeUnschedulable(w, r, true)
}

// HandleUncordonNode handles POST /api/v1/resources/nodes/:name/uncordon
func (h *Handler) HandleUncordonNode(w http.ResponseWriter, r *http.Request) {
	h.setNodeUnschedulable(w, r, false)
}

func (h *Handler) setNodeUnschedulable(w http.ResponseWriter, r *http.Request, unschedulable bool) {
	user, ok := requireUser(w, r)
	if !ok {
		return
	}
	name := chi.URLParam(r, "name")
	if !h.checkAccess(w, r, user, "update", kindNode, "") {
		return
	}
	cs, err := h.impersonatingClient(r, user)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create client", err.Error())
		return
	}

	action := "cordon"
	if !unschedulable {
		action = "uncordon"
	}

	patchData := fmt.Sprintf(`{"spec":{"unschedulable":%t}}`, unschedulable)
	result, err := cs.CoreV1().Nodes().Patch(r.Context(), name, types.StrategicMergePatchType, []byte(patchData), metav1.PatchOptions{})
	if err != nil {
		h.auditWrite(r, user, audit.ActionUpdate, "Node", "", name, audit.ResultFailure)
		mapK8sError(w, err, action, "Node", "", name)
		return
	}
	h.auditWrite(r, user, audit.ActionUpdate, "Node", "", name, audit.ResultSuccess)
	writeData(w, result)
}

// DrainRequest is the request body for node drain. Its defaults follow
// kubectl drain: DaemonSet pods are skipped, and a pod with emptyDir data or
// no controller blocks the drain unless the matching flag allows it.
type DrainRequest struct {
	// IgnoreDaemonSets skips DaemonSet pods (default true). When false, a
	// DaemonSet pod blocks the drain: evicting it is pointless, it returns.
	IgnoreDaemonSets bool `json:"ignoreDaemonSets"`
	// DeleteEmptyDirData allows evicting pods whose emptyDir data is lost.
	DeleteEmptyDirData bool `json:"deleteEmptyDirData"`
	// Force allows evicting pods no controller will recreate.
	Force bool `json:"force"`
	// TimeoutSeconds bounds the whole drain (default 300, at most 1800).
	TimeoutSeconds int `json:"timeout"`
}

// HandleDrainNode handles POST /api/v1/resources/nodes/:name/drain
// Returns 202 Accepted with a task ID for polling.
func (h *Handler) HandleDrainNode(w http.ResponseWriter, r *http.Request) {
	user, ok := requireUser(w, r)
	if !ok {
		return
	}
	name := chi.URLParam(r, "name")
	if !h.checkAccess(w, r, user, "update", kindNode, "") {
		return
	}

	req := DrainRequest{IgnoreDaemonSets: true}
	if err := decodeBody(w, r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid drain request body", "")
		return
	}
	timeout := drainTimeout(req.TimeoutSeconds)

	clusterID := middleware.ClusterIDFromContext(r.Context())
	taskID, created := h.TaskManager.CreateIfNoActive("drain", clusterID, name, "", user.Username)
	if !created {
		writeError(w, http.StatusConflict, "drain already in progress for node "+name, "")
		return
	}

	// The drain outlives the request: net/http cancels r.Context() as soon as
	// the 202 is written. It keeps the request's values but not its
	// cancellation, and stops at the drain timeout or when the TaskManager
	// cancels it (task finished, or its cluster was evicted). The cancel is
	// registered before client resolution so an eviction that lands while the
	// client is being built still stops the drain.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
	h.TaskManager.SetCancel(taskID, cancel)

	// Resolve the client on the request path, while the request's cluster
	// context is still authoritative, so a resolution failure is a 500 here
	// rather than a task that fails later.
	cs, err := h.clientForCluster(r.Context(), clusterID, user)
	if err != nil {
		h.Logger.Error("drain: failed to create client", "node", name, "clusterID", clusterID, "error", err)
		h.TaskManager.UpdateStatus(taskID, TaskStatusFailed, "failed to create client", 0)
		writeError(w, http.StatusInternalServerError, "failed to create client", "")
		return
	}

	h.TaskManager.UpdateStatus(taskID, TaskStatusRunning, "starting drain", 0)
	// The audit row records how the drain ended, so it is written when it
	// ends; this request copy keeps its values past the handler's return.
	auditReq := r.WithContext(context.WithoutCancel(r.Context()))

	go func() {
		finished := false
		recoverutil.Safe(h.Logger, "resources node drain", func() {
			ok, msg, progress := h.executeDrain(ctx, taskID, name, req, cs)
			status, result := TaskStatusFailed, audit.ResultFailure
			if ok {
				status, result = TaskStatusComplete, audit.ResultSuccess
			}
			h.auditWrite(auditReq, user, audit.ActionUpdate, "Node", "", name, result)
			h.TaskManager.UpdateStatus(taskID, status, msg, progress)
			finished = true
		})
		// Safety net, outside the recovered closure: a panic left the task
		// running and unaudited.
		if !finished {
			h.auditWrite(auditReq, user, audit.ActionUpdate, "Node", "", name, audit.ResultFailure)
			h.TaskManager.UpdateStatus(taskID, TaskStatusFailed, "drain stopped unexpectedly", 0)
		}
	}()

	writeJSON(w, http.StatusAccepted, api.Response{
		Data: map[string]string{
			"taskID":  taskID,
			"message": "drain started",
		},
	})
}

// clientForCluster resolves the impersonating clientset for the cluster the
// request targets. Both branches end in ClusterRouter.ClientForCluster; the
// split only keeps the remoteClient test override (see remoteClientFor) off
// the local path.
func (h *Handler) clientForCluster(ctx context.Context, clusterID string, user *auth.User) (kubernetes.Interface, error) {
	if k8s.IsLocalClusterID(clusterID) {
		return h.ClusterRouter.ClientForCluster(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups)
	}
	return h.remoteClientFor(ctx, clusterID, user)
}

// executeDrain cordons nodeName and evicts its pods through cs, recording
// progress on the task. It reports how the drain ended; the caller audits it
// and marks the task. A pod the request does not allow evicting fails the
// drain before any eviction, as kubectl drain does. It stops before the next
// eviction once ctx ends.
func (h *Handler) executeDrain(ctx context.Context, taskID, nodeName string, req DrainRequest, cs kubernetes.Interface) (ok bool, msg string, progress int) {
	if msg, stopped := drainStopped(ctx); stopped {
		return false, msg, 0
	}

	// Step 1: Cordon the node
	h.TaskManager.UpdateStatus(taskID, TaskStatusRunning, "cordoning node", 10)
	patchData := `{"spec":{"unschedulable":true}}`
	_, err := cs.CoreV1().Nodes().Patch(ctx, nodeName, types.StrategicMergePatchType, []byte(patchData), metav1.PatchOptions{})
	if err != nil {
		h.Logger.Error("drain: failed to cordon node", "node", nodeName, "error", err)
		return false, "failed to cordon node", 10
	}

	// Step 2: List pods on the node
	h.TaskManager.UpdateStatus(taskID, TaskStatusRunning, "listing pods on node", 20)
	podList, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: fields.SelectorFromSet(fields.Set{"spec.nodeName": nodeName}).String(),
	})
	if err != nil {
		h.Logger.Error("drain: failed to list pods", "node", nodeName, "error", err)
		return false, "failed to list pods", 20
	}

	podsToEvict, blocked := planDrain(podList.Items, req)
	if len(blocked) > 0 {
		return false, "cannot drain: " + summarize(blocked, 5), 20
	}

	// Step 3: Evict pods one by one
	total := len(podsToEvict)
	for i, pod := range podsToEvict {
		progress := 30 + (70 * (i + 1) / max(total, 1))
		if msg, stopped := drainStopped(ctx); stopped {
			return false, msg, progress
		}
		h.TaskManager.UpdateStatus(taskID, TaskStatusRunning,
			fmt.Sprintf("evicting pod %s/%s (%d/%d)", pod.Namespace, pod.Name, i+1, total),
			progress,
		)

		if err := evictPod(ctx, cs, &pod); err != nil {
			h.Logger.Error("drain: failed to evict pod", "node", nodeName, "pod", pod.Namespace+"/"+pod.Name, "error", err)
			if msg, stopped := drainStopped(ctx); stopped {
				return false, fmt.Sprintf("%s waiting to evict pod %s/%s", msg, pod.Namespace, pod.Name), progress
			}
			return false, fmt.Sprintf("failed to evict pod %s/%s", pod.Namespace, pod.Name), progress
		}
	}

	return true, fmt.Sprintf("drain complete — %d pods evicted", total), 100
}

// drainStopped reports whether ctx has ended, with the message to record.
func drainStopped(ctx context.Context) (string, bool) {
	if ctx.Err() == nil {
		return "", false
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "drain timed out", true
	}
	return "drain cancelled", true
}

// planDrain splits a node's pods into those to evict and, as
// "namespace/name: reason", those the request does not allow evicting.
// Mirror pods (owned by the kubelet) are left alone, as are DaemonSet pods
// when IgnoreDaemonSets is set. A finished pod holds no running workload, so
// it is evicted whatever its owner or volumes.
func planDrain(pods []corev1.Pod, req DrainRequest) (evict []corev1.Pod, blocked []string) {
	for _, pod := range pods {
		if _, isMirror := pod.Annotations["kubernetes.io/config.mirror"]; isMirror {
			continue
		}
		if isDaemonSetPod(&pod) {
			if !req.IgnoreDaemonSets {
				blocked = append(blocked, pod.Namespace+"/"+pod.Name+": managed by a DaemonSet (set ignoreDaemonSets)")
			}
			continue
		}
		finished := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
		switch {
		case finished:
		case !req.Force && metav1.GetControllerOf(&pod) == nil:
			blocked = append(blocked, pod.Namespace+"/"+pod.Name+": no controller will recreate it (set force)")
			continue
		case !req.DeleteEmptyDirData && hasEmptyDir(&pod):
			blocked = append(blocked, pod.Namespace+"/"+pod.Name+": its emptyDir data would be lost (set deleteEmptyDirData)")
			continue
		}
		evict = append(evict, pod)
	}
	return evict, blocked
}

func hasEmptyDir(pod *corev1.Pod) bool {
	for _, v := range pod.Spec.Volumes {
		if v.EmptyDir != nil {
			return true
		}
	}
	return false
}

// summarize joins the first n items and says how many more there are.
func summarize(items []string, n int) string {
	if len(items) <= n {
		return strings.Join(items, "; ")
	}
	return fmt.Sprintf("%s; and %d more", strings.Join(items[:n], "; "), len(items)-n)
}

func isDaemonSetPod(pod *corev1.Pod) bool {
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

// drainTimeout turns the request's seconds into the drain's bound: the
// default when unset, at most maxDrainTimeout. It clamps before converting so
// a huge value cannot overflow into a short timeout.
func drainTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultDrainTimeout
	}
	return time.Duration(min(seconds, int(maxDrainTimeout/time.Second))) * time.Second
}

// evictPod evicts pod, retrying while a PodDisruptionBudget refuses it
// (429) until ctx ends. A pod already gone counts as evicted. The UID
// precondition stops a retry from evicting a same-named replacement (a
// StatefulSet pod recreated elsewhere); the API answers that with 409.
func evictPod(ctx context.Context, cs kubernetes.Interface, pod *corev1.Pod) error {
	uid := pod.UID
	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pod.Name,
			Namespace: pod.Namespace,
		},
		DeleteOptions: &metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid},
		},
	}
	for {
		err := cs.CoreV1().Pods(pod.Namespace).EvictV1(ctx, eviction)
		switch {
		case err == nil, apierrors.IsNotFound(err), apierrors.IsConflict(err):
			return nil
		case !apierrors.IsTooManyRequests(err):
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(evictRetryInterval):
		}
	}
}
