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

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/k8s"
	k8syaml "github.com/kubecenter/kubecenter/internal/yaml"
)

const (
	// maxValuesBytes bounds the values YAML a request may carry.
	maxValuesBytes = 1 << 20
	// writeTimeout bounds one write run in the background. An install or
	// upgrade honours it (and a shutdown) through its context; Helm's
	// Rollback.Run and Uninstall.Run take no context, so those are bounded
	// only by their own sdkWaitTimeout (sdk.go rollback, uninstall).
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
		writeChanged(w)
	default:
		return previewGuard(w, d)
	}
	return false
}

// previewGuard refuses a release with an operation still pending, and one
// Helm's unbounded driver must not read.
func previewGuard(w http.ResponseWriter, d *ReleaseDetail) bool {
	if strings.HasPrefix(d.Status, "pending-") {
		writeBusy(w)
		return false
	}
	if unreadable(d) {
		httputil.WriteErrorWithReason(w, http.StatusUnprocessableEntity, "Part of this release could not be read, so it cannot be changed here", "release_unreadable", nil)
		return false
	}
	return true
}

func writeChanged(w http.ResponseWriter) {
	httputil.WriteErrorWithReason(w, http.StatusConflict, "The release changed since it was reviewed; review it again", "release_changed", nil)
}

func writeBusy(w http.ResponseWriter) {
	httputil.WriteErrorWithReason(w, http.StatusConflict, "Another operation on this release is still running", "release_busy", nil)
}

var (
	errReleaseChanged = errors.New("the release changed after it was checked")
	errReleaseBusy    = errors.New("another operation on the release is pending")
)

// stillAt re-reads the latest revision of name through ops and fails with
// errReleaseChanged unless it is still revision, or errReleaseBusy when an
// operation on it is pending. Helm's own lock refuses only a pending release,
// so this is what stops a write landing on a release another user changed
// after writeGuard ran.
func stillAt(ctx context.Context, ops releaseOps, name string, revision int) error {
	cur, err := ops.current(ctx, name, 0)
	switch {
	case err != nil:
		return err
	case cur.Version != revision:
		return errReleaseChanged
	case cur.Info != nil && cur.Info.Status.IsPending():
		return errReleaseBusy
	}
	return nil
}

// recheck runs stillAt for d before a write is accepted, writing any refusal.
func (h *Handler) recheck(w http.ResponseWriter, ctx context.Context, ops releaseOps, clusterID string, d *ReleaseDetail, what string) bool {
	switch err := stillAt(ctx, ops, d.Name, d.Revision); {
	case err == nil:
		return true
	case errors.Is(err, errReleaseChanged):
		writeChanged(w)
	case errors.Is(err, errReleaseBusy):
		writeBusy(w)
	default:
		h.writeSDKError(w, ctx, clusterID, what, err)
	}
	return false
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
	if err := k8syaml.CheckDocument([]byte(raw), new(k8syaml.MaxAliasGrowth)); err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidValues, err)
	}
	j, err := sigsyaml.YAMLToJSON([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: values are not valid YAML", errInvalidValues)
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
