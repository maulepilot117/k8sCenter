package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/chart/common/util"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"
	k8syaml "github.com/kubecenter/kubecenter/internal/yaml"
)

const (
	// maxValuesBytes bounds the values YAML a request may carry.
	maxValuesBytes = 1 << 20
	// writeTimeout bounds one upgrade or rollback run in the background.
	writeTimeout = 10 * time.Minute
)

// SetSelfRelease names the Helm release that deployed k8sCenter on the local
// cluster, which is never upgraded or rolled back from here.
func (h *Handler) SetSelfRelease(name, namespace string) {
	h.selfName, h.selfNamespace = name, namespace
}

// isSelf reports whether d on clusterID is k8sCenter's own release.
func (h *Handler) isSelf(clusterID string, d *ReleaseDetail) bool {
	return h.selfName != "" && k8s.IsLocalClusterID(clusterID) && d.Name == h.selfName && d.Namespace == h.selfNamespace
}

// unreadable reports whether part of d could not be read: a revision the
// bounded decoder refused, or a manifest it could not scan (which could hide
// a GitOps marker). Helm's own driver must not be pointed at such a release.
func unreadable(d *ReleaseDetail) bool {
	return d.UnreadableRevisions > 0 || d.ResourcesError != ""
}

// writeGuard refuses a write to d that could not be reviewed or would be
// undone, writing the refusal itself. Checked in this order: read-only,
// changed since the preview (expectRevision), another operation pending,
// partly unreadable.
func (h *Handler) writeGuard(w http.ResponseWriter, d *ReleaseDetail, clusterID string, expectRevision int) bool {
	switch {
	case d.ManagedBy != nil || h.isSelf(clusterID, d):
		httputil.WriteErrorWithReason(w, http.StatusConflict, "This release is managed elsewhere and is read-only here", "release_read_only", nil)
	case d.Revision != expectRevision:
		httputil.WriteErrorWithReason(w, http.StatusConflict, "The release changed since it was reviewed; review it again", "release_changed", nil)
	case strings.HasPrefix(d.Status, "pending-"):
		httputil.WriteErrorWithReason(w, http.StatusConflict, "Another operation on this release is still running", "release_busy", nil)
	default:
		return previewGuard(w, d)
	}
	return false
}

// previewGuard refuses a release Helm's unbounded driver must not read.
func previewGuard(w http.ResponseWriter, d *ReleaseDetail) bool {
	if unreadable(d) {
		httputil.WriteErrorWithReason(w, http.StatusUnprocessableEntity, "Part of this release could not be read, so it cannot be changed here", "release_unreadable", nil)
		return false
	}
	return true
}

// requireKubeUser refuses a user with no Kubernetes identity: the local REST
// config does not impersonate an empty name and would act as the service
// account.
func requireKubeUser(w http.ResponseWriter, user *auth.User) bool {
	if user.KubernetesUsername == "" {
		httputil.WriteError(w, http.StatusForbidden, "Your account has no Kubernetes identity", "")
		return false
	}
	return true
}

// valuesYAML is the YAML of the effective values ch renders with overrides:
// the chart's defaults coalesced with the overrides.
func valuesYAML(ch chart.Charter, overrides map[string]any) string {
	v, err := util.CoalesceValues(ch, overrides)
	if err != nil {
		return "# values could not be computed\n"
	}
	b, err := sigsyaml.Marshal(map[string]any(v))
	if err != nil {
		return "# values could not be computed\n"
	}
	return string(b)
}

var errInvalidValues = errors.New("invalid values")

// parseValues reads a user's values YAML: at most maxValuesBytes, no unsafe
// tags, no alias expansion bomb, and a mapping. Empty or null means none.
func parseValues(raw string) (map[string]any, error) {
	if len(raw) > maxValuesBytes {
		return nil, fmt.Errorf("%w: values exceed %d bytes", errInvalidValues, maxValuesBytes)
	}
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}, nil
	}
	if err := k8syaml.CheckSecurity([]byte(raw)); err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidValues, err)
	}
	j, err := sigsyaml.YAMLToJSON([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: values are not valid YAML", errInvalidValues)
	}
	if err := k8syaml.CheckExpansionRatio(len(raw), len(j)); err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidValues, err)
	}
	var v map[string]any
	if err := json.Unmarshal(j, &v); err != nil {
		return nil, fmt.Errorf("%w: values must be a mapping", errInvalidValues)
	}
	if v == nil {
		v = map[string]any{}
	}
	return v, nil
}

// writeInvalidValues answers a parseValues error; its text names only what
// the user sent.
func writeInvalidValues(w http.ResponseWriter, err error) {
	httputil.WriteErrorWithReason(w, http.StatusBadRequest, err.Error(), "invalid_values", nil)
}

// runAsync audits the start of a write to d (Detail suffixed " (started)"), runs fn in the background
// detached from the request (bounded by writeTimeout), then audits the
// outcome. fn's error is logged, never sent anywhere a user reads it.
func (h *Handler) runAsync(r *http.Request, user *auth.User, clusterID string, action audit.Action, d *ReleaseDetail, detail string, fn func(ctx context.Context) error) {
	h.auditEntry(r.Context(), r.RemoteAddr, user, clusterID, action, d, detail+" (started)", audit.ResultSuccess)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), writeTimeout)
	remote := r.RemoteAddr
	go recoverutil.Safe(h.logger, "helm "+string(action), func() {
		defer cancel()
		err := errors.New("panicked") // stays set if fn panics, so the outcome is still audited
		defer func() {
			result := audit.ResultSuccess
			if err != nil {
				result = audit.ResultFailure
				h.logger.Warn("helm write failed", "action", action, "cluster", clusterID,
					"namespace", d.Namespace, "release", d.Name, "error", err)
			}
			actx, acancel := recordCtx(ctx)
			defer acancel()
			h.auditEntry(actx, remote, user, clusterID, action, d, detail, result)
		}()
		err = fn(ctx)
	})
}
