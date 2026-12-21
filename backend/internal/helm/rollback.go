package helm

import (
	"context"
	"fmt"
	"net/http"

	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/httputil"
)

// RollbackPreviewRequest asks for a review of a rollback to Revision.
type RollbackPreviewRequest struct {
	Revision int `json:"revision"`
}

// RollbackPreview is the review of a rollback. FromRevision is the revision
// read as current, to send back as ExpectRevision.
type RollbackPreview struct {
	FromRevision          int    `json:"fromRevision"`
	ToRevision            int    `json:"toRevision"`
	FromVersion           string `json:"fromVersion"`
	ToVersion             string `json:"toVersion"`
	ValuesDiff            string `json:"valuesDiff"`
	ValuesDiffTruncated   bool   `json:"valuesDiffTruncated"`
	ManifestDiff          string `json:"manifestDiff"`
	ManifestDiffTruncated bool   `json:"manifestDiffTruncated"`
}

// RollbackRequest applies a reviewed rollback to Revision.
type RollbackRequest struct {
	Revision       int `json:"revision"`
	ExpectRevision int `json:"expectRevision"`
}

// checkRollbackTarget answers 400 invalid_revision for a revision that is not
// an earlier one, and 404 revision_not_found for one missing from d's history.
func checkRollbackTarget(w http.ResponseWriter, d *ReleaseDetail, revision int) bool {
	if revision < 1 || revision >= d.Revision {
		httputil.WriteErrorWithReason(w, http.StatusBadRequest, "Choose an earlier revision of this release", "invalid_revision", nil)
		return false
	}
	for _, h := range d.History {
		if h.Revision == revision {
			return true
		}
	}
	httputil.WriteErrorWithReason(w, http.StatusNotFound, "That revision is not in this release's history", "revision_not_found", nil)
	return false
}

// relChart is rel's chart, never nil and always with metadata (Helm's
// accessor dereferences it).
func relChart(rel *releasev1.Release) *chartv2.Chart {
	if rel.Chart == nil {
		return &chartv2.Chart{Metadata: &chartv2.Metadata{}}
	}
	if rel.Chart.Metadata == nil {
		c := *rel.Chart
		c.Metadata = &chartv2.Metadata{}
		return &c
	}
	return rel.Chart
}

func relVersion(rel *releasev1.Release) string { return chartMeta(relChart(rel)).Version }

// HandleRollbackPreview serves POST /helm/releases/{namespace}/{name}/rollback/preview.
func (h *Handler) HandleRollbackPreview(w http.ResponseWriter, r *http.Request) {
	r, cancel := preAccept(r)
	defer cancel()
	var body RollbackPreviewRequest
	user, clusterID, d, ok := h.beginWrite(w, r, &body)
	if !ok || !previewGuard(w, d) || !checkRollbackTarget(w, d, body.Revision) {
		return
	}
	ops, ok := h.opsFor(w, r, user, clusterID, d.Namespace)
	if !ok {
		return
	}
	ctx := r.Context()
	cur, err := ops.current(ctx, d.Name, 0)
	if err != nil {
		h.writeSDKError(w, ctx, clusterID, "Rollback preview", err)
		return
	}
	to, err := ops.current(ctx, d.Name, body.Revision)
	if err != nil {
		h.writeSDKError(w, ctx, clusterID, "Rollback preview", err)
		return
	}
	from, target := fmt.Sprintf("revision %d", cur.Version), fmt.Sprintf("revision %d", to.Version)
	p := RollbackPreview{FromRevision: cur.Version, ToRevision: to.Version, FromVersion: relVersion(cur), ToVersion: relVersion(to)}
	p.ValuesDiff, p.ValuesDiffTruncated = unifiedDiff(valuesYAML(relChart(cur), cur.Config), valuesYAML(relChart(to), to.Config), "values "+from, "values "+target)
	p.ManifestDiff, p.ManifestDiffTruncated = unifiedDiff(maskSecrets(cur.Manifest), maskSecrets(to.Manifest), "manifest "+from, "manifest "+target)
	h.auditEntry(ctx, r.RemoteAddr, user, clusterID, audit.ActionHelmValuesReveal, d, fmt.Sprintf("rollback preview %d -> %d", cur.Version, to.Version), audit.ResultSuccess)
	httputil.WriteData(w, p)
}

// HandleRollback serves POST /helm/releases/{namespace}/{name}/rollback: it
// answers 202 and rolls back in the background. It needs no linked source.
func (h *Handler) HandleRollback(w http.ResponseWriter, r *http.Request) {
	r, cancel := preAccept(r)
	defer cancel()
	var body RollbackRequest
	user, clusterID, d, ok := h.beginWrite(w, r, &body)
	if !ok || !h.writeGuard(w, d, clusterID, body.ExpectRevision) || !checkRollbackTarget(w, d, body.Revision) ||
		!h.canWriteStorage(w, r.Context(), user, clusterID, d.Namespace, storageWriteVerbs()) {
		return
	}
	ops, ok := h.opsFor(w, r, user, clusterID, d.Namespace)
	if !ok || !h.recheck(w, r.Context(), ops, clusterID, d, "Rollback") {
		return
	}
	detail := fmt.Sprintf("revision %d -> %d", d.Revision, body.Revision)
	h.startWrite(w, r, user, clusterID, "rollback", audit.ActionHelmRollback, d, detail, func(ctx context.Context) error {
		if err := stillAt(ctx, ops, d.Name, d.Revision); err != nil {
			return err
		}
		return ops.rollback(ctx, d.Name, body.Revision)
	})
}
