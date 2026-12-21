package helm

import (
	"context"
	"fmt"
	"net/http"

	"github.com/kubecenter/kubecenter/internal/audit"
)

// UninstallRequest removes a release last read at ExpectRevision.
type UninstallRequest struct {
	ExpectRevision int `json:"expectRevision"`
}

// HandleUninstall serves POST /helm/releases/{namespace}/{name}/uninstall: it
// answers 202 and uninstalls in the background, removing the release's whole
// history, then forgets its snapshot and link.
func (h *Handler) HandleUninstall(w http.ResponseWriter, r *http.Request) {
	r, cancel := preAccept(r)
	defer cancel()
	var body UninstallRequest
	user, clusterID, d, ok := h.beginWrite(w, r, &body)
	if !ok || !h.writeGuard(w, d, clusterID, body.ExpectRevision) ||
		!h.canWriteStorage(w, r.Context(), user, clusterID, d.Namespace, []string{"delete"}) {
		return
	}
	ops, ok := h.opsFor(w, r, user, clusterID, d.Namespace)
	if !ok || !h.recheck(w, r.Context(), ops, clusterID, d, "Uninstall") {
		return
	}
	h.startWrite(w, r, user, clusterID, "uninstall", audit.ActionHelmUninstall, d, fmt.Sprintf("revision %d", d.Revision), func(ctx context.Context) error {
		if err := stillAt(ctx, ops, d.Name, d.Revision); err != nil {
			return err
		}
		if err := ops.uninstall(ctx, d.Name); err != nil {
			return err
		}
		h.forgetRelease(ctx, ReleaseKey{clusterID, d.Namespace, d.Name})
		return nil
	})
}

// forgetRelease deletes the snapshot of a release just uninstalled, and with
// it its link and check. A failure is logged, never the uninstall's.
func (h *Handler) forgetRelease(ctx context.Context, k ReleaseKey) {
	if h.store == nil {
		return
	}
	sctx, cancel := recordCtx(ctx)
	defer cancel()
	if err := h.store.DeleteSnapshot(sctx, k); err != nil {
		h.logger.Warn("helm uninstalled release not forgotten", "cluster", k.ClusterID, "namespace", k.Namespace, "release", k.Release, "error", err)
	}
}
