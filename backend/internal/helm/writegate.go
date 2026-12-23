package helm

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// preAcceptBudget bounds everything an upgrade or rollback handler does
// before it answers (source lookup, chart download, permission check, the
// re-read of the release), so the answer is written well inside the
// server's 60s WriteTimeout: a 202 that is never delivered would leave a
// write running that the user was told failed. A var as a test seam.
var preAcceptBudget = 45 * time.Second

// writeSlots bounds background writes running at once, so the charts they
// hold in memory stay bounded.
var writeSlots = make(chan struct{}, 2)

// lastWriteTTL is how long the outcome of a write stays readable.
const lastWriteTTL = time.Hour

const (
	writeRunning   = "running"
	writeSucceeded = "succeeded"
	writeFailed    = "failed"
)

// preAccept bounds r's context by preAcceptBudget. Call the cancel func when
// the handler returns; the background write does not derive from it.
func preAccept(r *http.Request) (*http.Request, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(r.Context(), preAcceptBudget)
	return r.WithContext(ctx), cancel
}

// timedOut reports whether ctx ended because the pre-accept budget ran out
// (a client that went away cancels instead).
func timedOut(ctx context.Context) bool {
	return errors.Is(ctx.Err(), context.DeadlineExceeded)
}

func writeSourceTimeout(w http.ResponseWriter) {
	httputil.WriteErrorWithReason(w, http.StatusGatewayTimeout, "The chart source took too long; nothing was changed", "source_timeout", nil)
}

func writeClusterTimeout(w http.ResponseWriter) {
	httputil.WriteErrorWithReason(w, http.StatusGatewayTimeout, "The cluster took too long to answer; nothing was changed", "cluster_timeout", nil)
}

// accessChecker runs a SelfSubjectAccessReview as the user on a cluster;
// *resources.AccessChecker implements it.
type accessChecker interface {
	CanAccessGroupResource(ctx context.Context, clusterID, username string, groups []string, verb, apiGroup, resource, namespace string) (bool, error)
}

// SetAccessChecker wires the cluster-aware permission check a write runs
// before it is accepted.
func (h *Handler) SetAccessChecker(a accessChecker) { h.access = a }

// SetBaseContext sets the context background writes derive from: the
// process's shutdown context, so a shutdown cancels a running upgrade and
// Helm records it failed rather than leaving it pending.
func (h *Handler) SetBaseContext(ctx context.Context) { h.baseCtx = ctx }

// storageWriteVerbs are what Helm needs on Secrets to record a new revision
// (install, upgrade, rollback); an uninstall needs "delete". A fresh slice
// each call, so no caller can change what another checks.
func storageWriteVerbs() []string { return []string{"create", "update"} }

// canWriteStorage checks, as the user on clusterID, that they may use verbs
// on Secrets in namespace, where Helm keeps the release's revisions. Without
// that a write would fail before its storage changed, which the client's
// progress poll could not see.
func (h *Handler) canWriteStorage(w http.ResponseWriter, ctx context.Context, user *auth.User, clusterID, namespace string, verbs []string) bool {
	if h.access == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "Helm changes are not available", "")
		return false
	}
	if len(verbs) == 0 { // checking nothing must not read as allowed
		h.logger.Error("helm storage permission check called with no verbs", "cluster", clusterID)
		httputil.WriteError(w, http.StatusInternalServerError, "Your permissions on this cluster could not be checked", "")
		return false
	}
	for _, verb := range verbs {
		ok, err := h.access.CanAccessGroupResource(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups, verb, "", "secrets", namespace)
		switch {
		case err != nil && timedOut(ctx):
			writeClusterTimeout(w)
			return false
		case err != nil:
			h.logger.Warn("helm storage permission check failed", "cluster", clusterID, "error", err)
			httputil.WriteError(w, http.StatusBadGateway, "Your permissions on this cluster could not be checked", "")
			return false
		case !ok:
			httputil.WriteErrorWithReason(w, http.StatusForbidden, "You need permission to "+strings.Join(verbs, " and ")+" Secrets in this namespace to change a Helm release", "forbidden_storage", nil)
			return false
		}
	}
	return true
}

// LastWrite is the latest write started here on a release. Success shows as
// the release's revision moving past FromRevision (0 for an install); a
// write that failed before Helm recorded a revision shows only here.
type LastWrite struct {
	Action       string    `json:"action"` // "install", "upgrade", "rollback" or "uninstall"
	State        string    `json:"state"`  // "running", "succeeded" or "failed"
	FromRevision int       `json:"fromRevision"`
	At           time.Time `json:"at"`
	// Message is fixed text saying why a write failed; never Helm's error.
	Message string `json:"message,omitempty"`
}

// writeLog holds the LastWrite of each release, in memory, for lastWriteTTL.
type writeLog struct {
	mu sync.Mutex
	m  map[ReleaseKey]LastWrite
}

func (l *writeLog) set(k ReleaseKey, v LastWrite) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[ReleaseKey]LastWrite{}
	}
	for key, e := range l.m {
		if time.Since(e.At) > lastWriteTTL {
			delete(l.m, key)
		}
	}
	l.m[k] = v
}

// begin marks k running with v unless a write on k is already running,
// checked and marked under one lock so two requests cannot both start.
func (l *writeLog) begin(k ReleaseKey, v LastWrite) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.m[k]; ok && e.State == writeRunning && time.Since(e.At) <= lastWriteTTL {
		return false
	}
	if l.m == nil {
		l.m = map[ReleaseKey]LastWrite{}
	}
	l.m[k] = v
	return true
}

func (l *writeLog) get(k ReleaseKey) *LastWrite {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.m[k]
	if !ok || time.Since(e.At) > lastWriteTTL {
		return nil
	}
	return &e
}

// failureText is what a user is told of a failed write: fixed text, never
// the SDK's error, which can carry cluster internals.
func failureText(err error) string {
	switch {
	case errors.Is(err, errReleaseChanged):
		return "The release changed before the change started; nothing was changed"
	case errors.Is(err, errReleaseBusy):
		return "Another operation on this release was running; nothing was changed"
	case errors.Is(err, context.Canceled):
		return "k8sCenter shut down before the change finished"
	case errors.Is(err, context.DeadlineExceeded):
		return "The change did not finish in time"
	}
	if _, msg := chartRefusal(err); msg != "" { // the log leaves its message out
		return "The chart refused to render; preview the change to see why"
	}
	return "Helm reported an error; the server log has the details"
}

// startWrite runs fn in the background and answers 202 with the revision it
// replaces, unless the pre-accept budget already ran out (504), two writes
// are running (503) or a write on the same release is running (409). kind is "install", "upgrade", "rollback" or
// "uninstall"; an install's d has revision 0. The start and the
// outcome are audited and kept as the release's LastWrite; fn's error is
// logged, never sent anywhere a user reads it.
func (h *Handler) startWrite(w http.ResponseWriter, r *http.Request, user *auth.User, clusterID, kind string, action audit.Action, d *ReleaseDetail, detail string, fn func(ctx context.Context) error) {
	if timedOut(r.Context()) {
		if kind == "install" || kind == "upgrade" { // the budget went on the chart download
			writeSourceTimeout(w)
		} else {
			writeClusterTimeout(w)
		}
		return
	}
	select {
	case writeSlots <- struct{}{}:
	default:
		httputil.WriteErrorWithReason(w, http.StatusServiceUnavailable, "Two Helm changes are already running; try again shortly", "writes_busy", nil)
		return
	}
	k := ReleaseKey{clusterID, d.Namespace, d.Name}
	// A second write on the release would fail on Helm's storage and overwrite the first's LastWrite.
	if !h.writes.begin(k, LastWrite{Action: kind, State: writeRunning, FromRevision: d.Revision, At: time.Now()}) {
		<-writeSlots
		httputil.WriteErrorWithReason(w, http.StatusConflict, "A change to this release started here is still running", "write_in_progress", nil)
		return
	}
	h.auditEntry(r.Context(), r.RemoteAddr, user, clusterID, action, d, detail+" (started)", audit.ResultSuccess)
	ctx, cancel := context.WithTimeout(h.baseCtx, writeTimeout)
	remote := r.RemoteAddr
	go func() {
		defer func() { <-writeSlots }() // outside Safe, so a panic still frees the slot
		recoverutil.Safe(h.logger, "helm "+kind, func() {
			defer cancel()
			err := errors.New("panicked") // stays set if fn panics, so the outcome is still recorded
			defer func() {
				result, outcome := audit.ResultSuccess, LastWrite{Action: kind, State: writeSucceeded, FromRevision: d.Revision, At: time.Now()}
				if err != nil {
					result, outcome.State, outcome.Message = audit.ResultFailure, writeFailed, failureText(err)
					h.logger.Warn("helm write failed", "action", action, "cluster", clusterID,
						"namespace", d.Namespace, "release", d.Name, "error", loggable(err))
				}
				h.writes.set(k, outcome)
				actx, acancel := recordCtx(ctx)
				defer acancel()
				h.auditEntry(actx, remote, user, clusterID, action, d, detail, result)
			}()
			err = fn(ctx)
		})
	}()
	httputil.WriteJSON(w, http.StatusAccepted, api.Response{Data: WriteAccepted{Revision: d.Revision}})
}
