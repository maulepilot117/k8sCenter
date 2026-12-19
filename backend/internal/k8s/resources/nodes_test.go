package resources

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

const drainNode = "node-1"

// recordingAudit captures audit entries so a test can assert which cluster a
// write was attributed to.
type recordingAudit struct {
	mu      sync.Mutex
	entries []audit.Entry
}

func (a *recordingAudit) Log(_ context.Context, e audit.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	return nil
}

func (a *recordingAudit) snapshot() []audit.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]audit.Entry(nil), a.entries...)
}

// drainObjects returns a node plus two ReplicaSet pods scheduled on it.
func drainObjects() []runtime.Object {
	return []runtime.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: drainNode}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "default", OwnerReferences: ownedBy("ReplicaSet")},
			Spec:       corev1.PodSpec{NodeName: drainNode},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "web-2", Namespace: "default", OwnerReferences: ownedBy("ReplicaSet")},
			Spec:       corev1.PodSpec{NodeName: drainNode},
		},
	}
}

func ownedBy(kind string) []metav1.OwnerReference {
	yes := true
	return []metav1.OwnerReference{{Kind: kind, Name: "owner", Controller: &yes}}
}

// remoteDrainHandler builds a Handler whose local informer clientset holds a
// same-named node and pods, and whose remote client resolves to a separate
// fake seeded with the same shape. Any action on the local fake means the
// drain ran against the wrong cluster.
func remoteDrainHandler(t *testing.T) (*Handler, *fake.Clientset, *fake.Clientset, *recordingAudit) {
	t.Helper()
	h, local := testHandler(t, drainObjects()...)
	remote := fake.NewSimpleClientset(drainObjects()...)
	h.remoteClient = func(_ context.Context, clusterID string, _ *auth.User) (kubernetes.Interface, error) {
		if clusterID != remoteTestClusterID {
			t.Errorf("remote client resolved for cluster %q, want %q", clusterID, remoteTestClusterID)
		}
		return remote, nil
	}
	rec := &recordingAudit{}
	h.AuditLogger = rec
	return h, local, remote, rec
}

// drainRequest builds a drain request for drainNode targeting clusterID. The
// returned cancel func ends the request context, as net/http does once the
// handler returns.
func drainRequest(clusterID string) (*http.Request, context.CancelFunc) {
	return drainRequestWithBody(clusterID, `{"ignoreDaemonSets":true}`)
}

// drainRequestWithBody is drainRequest with its JSON body; "" sends none.
func drainRequestWithBody(clusterID, body string) (*http.Request, context.CancelFunc) {
	req := requestWithUser("POST", "/api/v1/resources/nodes/"+drainNode+"/drain", body)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", drainNode)
	ctx, cancel := context.WithCancel(req.Context())
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	ctx = middleware.WithClusterID(ctx, clusterID)
	return req.WithContext(ctx), cancel
}

// doDrain fires HandleDrainNode for clusterID and then cancels the request
// context, the way the server does once the handler returns.
func doDrain(h *Handler, clusterID string) *httptest.ResponseRecorder {
	req, cancel := drainRequest(clusterID)
	rr := httptest.NewRecorder()
	h.HandleDrainNode(rr, req)
	cancel()
	return rr
}

// startDrain starts a drain that must be accepted and returns its task id.
func startDrain(t *testing.T, h *Handler, clusterID string) string {
	t.Helper()
	return acceptedTaskID(t, doDrain(h, clusterID))
}

// acceptedTaskID returns the task id of a drain the handler accepted.
func acceptedTaskID(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	if rr.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Data struct {
			TaskID string `json:"taskID"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.Data.TaskID == "" {
		t.Fatalf("no task id in response (%v): %s", err, rr.Body.String())
	}
	return resp.Data.TaskID
}

// waitTerminal polls until the task is complete or failed.
func waitTerminal(t *testing.T, tm *TaskManager, id string) *Task {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		task, ok := tm.Get(id)
		if !ok {
			t.Fatalf("task %s disappeared", id)
		}
		if task.Status == TaskStatusComplete || task.Status == TaskStatusFailed {
			return task
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("task %s did not finish", id)
	return nil
}

// drainActions returns the actions on cs other than the informers' own list
// and watch calls, which start asynchronously and say nothing about which
// cluster a drain acted on.
func drainActions(cs *fake.Clientset) []k8stesting.Action {
	var out []k8stesting.Action
	for _, a := range cs.Actions() {
		if a.GetVerb() == "watch" || (a.GetVerb() == "list" && a.GetNamespace() == "" && !isDrainPodList(a)) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// isDrainPodList reports whether a is the drain's pod listing, which carries
// the spec.nodeName field selector the informers never use.
func isDrainPodList(a k8stesting.Action) bool {
	l, ok := a.(k8stesting.ListAction)
	return ok && l.GetListRestrictions().Fields != nil && !l.GetListRestrictions().Fields.Empty()
}

func countEvictions(cs *fake.Clientset) int {
	n := 0
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" && a.GetSubresource() == "eviction" {
			n++
		}
	}
	return n
}

func TestDrain_RemoteCompletesAfterRequestEnds(t *testing.T) {
	h, local, remote, rec := remoteDrainHandler(t)

	id := startDrain(t, h, remoteTestClusterID)
	task := waitTerminal(t, h.TaskManager, id)

	if task.Status != TaskStatusComplete {
		t.Fatalf("drain ended %s (%q), want complete", task.Status, task.Message)
	}
	if got := countEvictions(remote); got != 2 {
		t.Errorf("remote evictions = %d, want 2", got)
	}
	if acts := drainActions(local); len(acts) != 0 {
		t.Errorf("local cluster recorded %d drain actions, want 0: %v", len(acts), acts)
	}
	if task.ClusterID != remoteTestClusterID {
		t.Errorf("task cluster = %q, want %q", task.ClusterID, remoteTestClusterID)
	}
	entries := rec.snapshot()
	if len(entries) != 1 || entries[0].ClusterID != remoteTestClusterID {
		t.Errorf("audit entries = %+v, want one entry for %q", entries, remoteTestClusterID)
	}
}

func TestDrain_RemoteClientFailureReturns500WithoutTask(t *testing.T) {
	h, local, _, _ := remoteDrainHandler(t)
	h.remoteClient = func(context.Context, string, *auth.User) (kubernetes.Interface, error) {
		return nil, context.DeadlineExceeded
	}

	rr := doDrain(h, remoteTestClusterID)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d: %s", rr.Code, rr.Body.String())
	}
	if h.TaskManager.HasActiveTask("drain", remoteTestClusterID, drainNode) {
		t.Error("a failed client resolution must not leave an active task")
	}
	if acts := drainActions(local); len(acts) != 0 {
		t.Errorf("local cluster recorded %d drain actions, want 0: %v", len(acts), acts)
	}
}

func TestDrain_PanicMarksTaskFailed(t *testing.T) {
	h, _, remote, rec := remoteDrainHandler(t)
	remote.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		panic("boom")
	})

	id := startDrain(t, h, remoteTestClusterID)
	task := waitTerminal(t, h.TaskManager, id)

	if task.Status != TaskStatusFailed {
		t.Fatalf("drain ended %s, want failed", task.Status)
	}
	if countEvictions(remote) != 0 {
		t.Error("no pod may be evicted after the cordon panicked")
	}
	if entries := rec.snapshot(); len(entries) != 1 || entries[0].Result != audit.ResultFailure {
		t.Errorf("audit entries = %+v, want one failure", entries)
	}
}

func TestDrain_MalformedBodyIs400WithoutTask(t *testing.T) {
	h, _, remote, _ := remoteDrainHandler(t)
	req, cancel := drainRequestWithBody(remoteTestClusterID, `{"timeout":"soon"}`)
	defer cancel()
	rr := httptest.NewRecorder()
	h.HandleDrainNode(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if h.TaskManager.HasActiveTask("drain", remoteTestClusterID, drainNode) {
		t.Error("a rejected body must not start a drain")
	}
	if len(drainActions(remote)) != 0 {
		t.Error("a rejected body must not touch the cluster")
	}
}

// With no body the kubectl defaults apply: DaemonSet pods are skipped.
func TestDrain_EmptyBodySkipsDaemonSetPods(t *testing.T) {
	h, _, remote, _ := remoteDrainHandler(t)
	ds := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: "default", OwnerReferences: ownedBy("DaemonSet")},
		Spec:       corev1.PodSpec{NodeName: drainNode},
	}
	if err := remote.Tracker().Add(ds); err != nil {
		t.Fatal(err)
	}

	req, cancel := drainRequestWithBody(remoteTestClusterID, "")
	rr := httptest.NewRecorder()
	h.HandleDrainNode(rr, req)
	cancel()
	task := waitTerminal(t, h.TaskManager, acceptedTaskID(t, rr))
	if task.Status != TaskStatusComplete {
		t.Fatalf("drain ended %s (%q), want complete", task.Status, task.Message)
	}
	if got := countEvictions(remote); got != 2 {
		t.Errorf("evictions = %d, want 2 (the DaemonSet pod skipped)", got)
	}
}

// An eviction a PodDisruptionBudget keeps refusing ends when the drain's
// timeout does, and the task says so.
func TestDrain_BudgetBlockedEvictionTimesOut(t *testing.T) {
	h, _, remote, _ := remoteDrainHandler(t)
	remote.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		return true, nil, apierrors.NewTooManyRequests("disruption budget", 1)
	})

	req, cancel := drainRequestWithBody(remoteTestClusterID, `{"timeout":1}`)
	rr := httptest.NewRecorder()
	h.HandleDrainNode(rr, req)
	cancel()
	task := waitTerminal(t, h.TaskManager, acceptedTaskID(t, rr))
	if task.Status != TaskStatusFailed || !strings.Contains(task.Message, "drain timed out waiting to evict") {
		t.Fatalf("drain ended %s (%q), want failed with a timeout", task.Status, task.Message)
	}
}

func TestDrain_SameNodeNameOnDifferentClustersDoNotCollide(t *testing.T) {
	h, _, remote, _ := remoteDrainHandler(t)
	// Hold the remote drain at the pod listing so it stays active.
	release := make(chan struct{})
	remote.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		<-release
		return false, nil, nil
	})
	defer close(release)

	h.TaskManager.Create("drain", "local", drainNode, "", "admin")
	if h.TaskManager.HasActiveTask("drain", remoteTestClusterID, drainNode) {
		t.Fatal("a local drain must not count as active on the remote cluster")
	}

	startDrain(t, h, remoteTestClusterID)

	if rr := doDrain(h, remoteTestClusterID); rr.Code != http.StatusConflict {
		t.Errorf("second drain of the same node on the same cluster: got %d, want 409", rr.Code)
	}
}

func TestDrain_ClusterEvictionCancelsRunningDrain(t *testing.T) {
	h, _, remote, _ := remoteDrainHandler(t)
	listed := make(chan struct{})
	release := make(chan struct{})
	remote.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		close(listed)
		<-release
		return false, nil, nil
	})

	id := startDrain(t, h, remoteTestClusterID)
	<-listed
	h.TaskManager.CancelCluster(remoteTestClusterID)
	close(release)
	task := waitTerminal(t, h.TaskManager, id)

	if task.Status != TaskStatusFailed || !strings.Contains(task.Message, "cluster removed") {
		t.Fatalf("drain ended %s (%q), want failed with a cluster-removed message", task.Status, task.Message)
	}
	if got := countEvictions(remote); got != 0 {
		t.Errorf("remote evictions after cancellation = %d, want 0", got)
	}
}

func TestTaskManager_CancelClusterLeavesOtherClustersRunning(t *testing.T) {
	tm := NewTaskManager()
	localID := tm.Create("drain", "local", drainNode, "", "admin")
	remoteID := tm.Create("drain", remoteTestClusterID, drainNode, "", "admin")
	var localCancelled, remoteCancelled bool
	tm.SetCancel(localID, func() { localCancelled = true })
	tm.SetCancel(remoteID, func() { remoteCancelled = true })
	tm.UpdateStatus(localID, TaskStatusRunning, "draining", 10)
	tm.UpdateStatus(remoteID, TaskStatusRunning, "draining", 10)

	tm.CancelCluster(remoteTestClusterID)

	if !remoteCancelled || localCancelled {
		t.Errorf("cancelled local=%v remote=%v, want only remote", localCancelled, remoteCancelled)
	}
	if task, _ := tm.Get(localID); task.Status != TaskStatusRunning {
		t.Errorf("local task status = %s, want running", task.Status)
	}
	// A late status write from the cancelled drain must not overwrite the
	// cluster-removed outcome.
	tm.UpdateStatus(remoteID, TaskStatusFailed, "failed to list pods", 20)
	if task, _ := tm.Get(remoteID); !strings.Contains(task.Message, "cluster removed") {
		t.Errorf("remote task message = %q, want the cluster-removed outcome kept", task.Message)
	}
}

func TestDrain_ConcurrentRequestsForSameNodeStartOneDrain(t *testing.T) {
	h, _, remote, _ := remoteDrainHandler(t)
	// Slow client resolution widens the window between the duplicate check
	// and task creation.
	h.remoteClient = func(context.Context, string, *auth.User) (kubernetes.Interface, error) {
		time.Sleep(50 * time.Millisecond)
		return remote, nil
	}

	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- doDrain(h, remoteTestClusterID).Code
		}()
	}
	wg.Wait()
	close(codes)

	got := map[int]int{}
	for c := range codes {
		got[c]++
	}
	if got[http.StatusAccepted] != 1 || got[http.StatusConflict] != 1 {
		t.Fatalf("status codes = %v, want exactly one 202 and one 409", got)
	}
}

func TestDrain_ClusterRemovedDuringClientResolutionStopsDrain(t *testing.T) {
	h, _, remote, _ := remoteDrainHandler(t)
	h.remoteClient = func(context.Context, string, *auth.User) (kubernetes.Interface, error) {
		// The cluster is deregistered while the client is being resolved.
		h.TaskManager.CancelCluster(remoteTestClusterID)
		return remote, nil
	}

	id := startDrain(t, h, remoteTestClusterID)
	task := waitTerminal(t, h.TaskManager, id)

	if task.Status != TaskStatusFailed || !strings.Contains(task.Message, "cluster removed") {
		t.Fatalf("drain ended %s (%q), want failed with a cluster-removed message", task.Status, task.Message)
	}
	for _, a := range remote.Actions() {
		if a.GetVerb() == "patch" || a.GetSubresource() == "eviction" {
			t.Errorf("drain acted on a removed cluster: %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

func TestPlanDrain(t *testing.T) {
	pod := func(name string, owner string, emptyDir bool, phase corev1.PodPhase) corev1.Pod {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}, Status: corev1.PodStatus{Phase: phase}}
		if owner != "" {
			p.OwnerReferences = ownedBy(owner)
		}
		if emptyDir {
			p.Spec.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
		}
		return p
	}
	mirror := pod("mirror", "", false, corev1.PodRunning)
	mirror.Annotations = map[string]string{"kubernetes.io/config.mirror": "x"}
	pods := []corev1.Pod{
		pod("web", "ReplicaSet", false, corev1.PodRunning),
		pod("cache", "ReplicaSet", true, corev1.PodRunning),
		pod("bare", "", false, corev1.PodRunning),
		pod("agent", "DaemonSet", false, corev1.PodRunning),
		pod("done", "", true, corev1.PodSucceeded),
		mirror,
	}

	for _, tc := range []struct {
		name        string
		req         DrainRequest
		wantEvict   []string
		wantBlocked []string
	}{
		{"defaults block emptyDir and unowned", DrainRequest{IgnoreDaemonSets: true},
			[]string{"web", "done"}, []string{"cache", "bare"}},
		{"flags allow them", DrainRequest{IgnoreDaemonSets: true, DeleteEmptyDirData: true, Force: true},
			[]string{"web", "cache", "bare", "done"}, nil},
		{"daemonset pods block unless ignored", DrainRequest{DeleteEmptyDirData: true, Force: true},
			[]string{"web", "cache", "bare", "done"}, []string{"agent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evict, blocked := planDrain(pods, tc.req)
			var gotEvict, gotBlocked []string
			for _, p := range evict {
				gotEvict = append(gotEvict, p.Name)
			}
			for _, b := range blocked {
				gotBlocked = append(gotBlocked, strings.TrimPrefix(strings.SplitN(b, ":", 2)[0], "ns/"))
			}
			if strings.Join(gotEvict, ",") != strings.Join(tc.wantEvict, ",") {
				t.Errorf("evict = %v; want %v", gotEvict, tc.wantEvict)
			}
			if strings.Join(gotBlocked, ",") != strings.Join(tc.wantBlocked, ",") {
				t.Errorf("blocked = %v; want %v", gotBlocked, tc.wantBlocked)
			}
		})
	}
}

// A blocked pod fails the drain before any eviction, and the audit row says
// it failed rather than recording success when the drain started.
func TestDrain_BlockedPodFailsBeforeEvictingAndIsAuditedAsFailure(t *testing.T) {
	h, _, remote, rec := remoteDrainHandler(t)
	bare := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "bare", Namespace: "default"},
		Spec:       corev1.PodSpec{NodeName: drainNode},
	}
	if err := remote.Tracker().Add(bare); err != nil {
		t.Fatal(err)
	}

	task := waitTerminal(t, h.TaskManager, startDrain(t, h, remoteTestClusterID))
	if task.Status != TaskStatusFailed || !strings.Contains(task.Message, "default/bare") {
		t.Fatalf("drain = %s %q; want failed naming default/bare", task.Status, task.Message)
	}
	if n := countEvictions(remote); n != 0 {
		t.Errorf("evictions = %d; want none", n)
	}
	entries := rec.snapshot()
	if len(entries) != 1 || entries[0].Result != audit.ResultFailure {
		t.Errorf("audit = %+v; want one failure", entries)
	}
}

// An eviction a PodDisruptionBudget refuses (429) is retried, not fatal.
func TestEvictPod_RetriesDisruptionBudgetRefusal(t *testing.T) {
	prev := evictRetryInterval
	evictRetryInterval = time.Millisecond
	t.Cleanup(func() { evictRetryInterval = prev })

	cs := fake.NewSimpleClientset()
	calls := 0
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		calls++
		if calls < 3 {
			return true, nil, apierrors.NewTooManyRequests("budget", 1)
		}
		return true, nil, nil
	})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "ns"}}
	if err := evictPod(t.Context(), cs, pod); err != nil {
		t.Fatalf("evictPod: %v", err)
	}
	if calls != 3 {
		t.Errorf("eviction attempts = %d; want 3", calls)
	}
}

// A retry must not evict a same-named replacement: the eviction carries the
// original pod's UID, and the API's 409 for a UID mismatch means it is gone.
func TestEvictPod_PinsTheUIDAndTreatsAMismatchAsGone(t *testing.T) {
	cs := fake.NewSimpleClientset()
	var sent *policyv1.Eviction
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "eviction" {
			return false, nil, nil
		}
		sent = a.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction)
		return true, nil, apierrors.NewConflict(corev1.Resource("pods"), "web", nil)
	})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "ns", UID: "uid-1"}}
	if err := evictPod(t.Context(), cs, pod); err != nil {
		t.Fatalf("evictPod: %v; want a UID mismatch to count as evicted", err)
	}
	if sent == nil || sent.DeleteOptions == nil || sent.DeleteOptions.Preconditions == nil ||
		sent.DeleteOptions.Preconditions.UID == nil || *sent.DeleteOptions.Preconditions.UID != "uid-1" {
		t.Fatalf("eviction = %+v; want a UID precondition of uid-1", sent)
	}
}

func TestDrainTimeout(t *testing.T) {
	for _, tc := range []struct {
		seconds int
		want    time.Duration
	}{
		{0, defaultDrainTimeout},
		{-5, defaultDrainTimeout},
		{60, time.Minute},
		{1800, maxDrainTimeout},
		{1801, maxDrainTimeout},
		// Multiplied first, this wraps to a negative or tiny duration.
		{1 << 62, maxDrainTimeout},
	} {
		if got := drainTimeout(tc.seconds); got != tc.want {
			t.Errorf("drainTimeout(%d) = %v; want %v", tc.seconds, got, tc.want)
		}
	}
}

// The timeout field is seconds: 300 is five minutes, not 300ns.
func TestDrain_TimeoutIsSeconds(t *testing.T) {
	h, _, _, _ := remoteDrainHandler(t)
	req, cancel := drainRequest(remoteTestClusterID)
	defer cancel()
	req.Body = io.NopCloser(strings.NewReader(`{"timeout":300}`))
	rr := httptest.NewRecorder()
	h.HandleDrainNode(rr, req)
	task := waitTerminal(t, h.TaskManager, func() string {
		var resp struct {
			Data struct {
				TaskID string `json:"taskID"`
			} `json:"data"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &resp)
		return resp.Data.TaskID
	}())
	if task.Status != TaskStatusComplete {
		t.Fatalf("drain = %s %q; want complete", task.Status, task.Message)
	}
}
