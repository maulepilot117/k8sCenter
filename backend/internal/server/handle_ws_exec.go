package server

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/k8s/resources"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

// execWSRoute is the in-band exec route: it must name its cluster, and only
// the local cluster runs a shell until remote exec ships.
var execWSRoute = wsRoute{requireCluster: true, auditAction: audit.ActionCreate, auditKind: "Pod/exec"}

// execStreamEnds are a shell's lifecycle ends. Only sessionEnded is used: a
// shell does not end at token expiry, but does end when its local user's
// session is signed out (passkey plan KTD21).
var execStreamEnds = newStreamEnds("the shell", "this shell")

// wsExecHandler serves WS /api/v1/ws/exec/{namespace}/{name}/{container}.
// Every request authenticates in-band; an Authorization header is ignored.
func (s *Server) wsExecHandler() http.Handler {
	return middleware.WSClusterContext(http.HandlerFunc(s.handleWSExec))
}

// handleWSExec opens a pod shell after in-band auth. Protocol: the client
// sends an auth frame naming its cluster, then input and resize frames.
func (s *Server) handleWSExec(w http.ResponseWriter, r *http.Request) {
	if resources.ExecAtCapacity() {
		http.Error(w, "too many exec connections", http.StatusServiceUnavailable)
		return
	}

	conn, user, reqCtx := s.wsAuthAndUpgradeFor(w, r, execWSRoute)
	if conn == nil {
		return
	}
	defer conn.Close()

	ns := chi.URLParam(r, "namespace")
	name := chi.URLParam(r, "name")
	container := chi.URLParam(r, "container")
	if ns == "" || name == "" || !resources.ValidateK8sName(ns) || !resources.ValidateK8sName(name) {
		conn.WriteJSON(map[string]any{"type": "error", "message": "invalid namespace or pod name"})
		return
	}
	if container != "" && !resources.ValidContainerName(container) {
		conn.WriteJSON(map[string]any{"type": "error", "message": "invalid container name"})
		return
	}

	// refuse ends the session with a reasoned frame and a failure audit row
	// naming the pod.
	refuse := func(clusterID, reason, message string) {
		if s.AuditLogger != nil {
			entry := s.newAuditEntry(r, user.Username, audit.ActionCreate, audit.ResultFailure)
			entry.ClusterID = s.auditClusterID(clusterID)
			entry.ResourceKind = execWSRoute.auditKind
			entry.ResourceNamespace = ns
			entry.ResourceName = name
			entry.Detail = "ws exec refused: " + reason
			s.AuditLogger.Log(reqCtx, entry)
		}
		conn.WriteJSON(map[string]any{"type": "error", "message": message, "reason": reason})
	}

	// Opening a shell needs a step-up window (R23, KTD7). Auth is in-band,
	// so this check runs after the upgrade, but before anything reaches a
	// cluster. It runs before the cluster checks so the reason a client
	// sees is the one it can act on.
	if _, active, err := s.StepUpGrants.Active(reqCtx, user.SessionID, user.ID); err != nil {
		s.Logger.Error("reading step-up grant", "error", err, "user", user.Username)
		conn.WriteJSON(map[string]any{"type": "error", "message": "could not check identity confirmation; try again"})
		return
	} else if !active {
		methods, err := s.stepUpMethods(reqCtx, user)
		if err != nil {
			s.Logger.Error("reading step-up methods", "error", err, "user", user.Username)
			conn.WriteJSON(map[string]any{"type": "error", "message": "could not check identity confirmation; try again"})
			return
		}
		if s.AuditLogger != nil {
			entry := s.newAuditEntry(r, user.Username, audit.ActionStepUp, audit.ResultDenied)
			entry.ClusterID = s.auditClusterID(middleware.ClusterIDFromContext(reqCtx))
			entry.ResourceKind = execWSRoute.auditKind
			entry.ResourceNamespace = ns
			entry.ResourceName = name
			entry.Detail = "step-up required: ws exec"
			s.AuditLogger.Log(reqCtx, entry)
		}
		conn.WriteJSON(map[string]any{
			"type":          "error",
			"message":       "confirm your identity to open a terminal",
			"reason":        stepUpRequiredReason,
			"methods":       methods,
			"windowSeconds": stepUpWindowSeconds,
		})
		return
	}

	// The helper refuses a remote in-band cluster; a remote X-Cluster-ID
	// header with no in-band cluster reaches here and is refused the same way.
	clusterID := middleware.ClusterIDFromContext(reqCtx)
	if !k8s.IsLocalClusterID(clusterID) {
		refuse(clusterID, string(k8s.ReasonUnsupportedPlatform), "pod exec is not available on remote clusters")
		return
	}

	allowed, err := s.ResourceHandler.AccessChecker.CanAccess(
		reqCtx, clusterID, user.KubernetesUsername, user.KubernetesGroups, "create", "pods/exec", ns,
	)
	if err != nil {
		s.Logger.Error("exec access check failed", "error", err, "user", user.Username)
		conn.WriteJSON(map[string]any{"type": "error", "message": "failed to check permissions"})
		return
	}
	if !allowed {
		refuse(clusterID, string(k8s.ReasonForbidden), "you do not have permission to create pods/exec in namespace "+ns)
		return
	}

	// The shell runs on a context that ends when the user's session is
	// signed out, and then says why as its final frame.
	ctx, cancel := context.WithCancelCause(reqCtx)
	defer cancel(nil)
	s.watchSessionEpoch(ctx, cancel, execStreamEnds.sessionEnded, user, "ws exec session epoch")
	s.ResourceHandler.RunExecSession(r.WithContext(ctx), conn, user, ns, name, container)
	writeStreamEnd(conn, ctx)
}
