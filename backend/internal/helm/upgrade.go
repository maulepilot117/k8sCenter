package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/kube"
	"helm.sh/helm/v4/pkg/release"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/client-go/rest"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/pkg/api"
)

const (
	// maxWriteBody bounds an upgrade or rollback request body; values inside
	// it are bounded again by parseValues once decoded.
	maxWriteBody = 4 << 20
	// maxChangelog bounds the chart's artifacthub.io/changes text sent back.
	maxChangelog = 8 << 10
	// sdkWaitTimeout is how long an upgrade or rollback waits for its
	// resources to become ready.
	sdkWaitTimeout = 5 * time.Minute
	maxHistory     = 10
)

// chartSlots bounds concurrent chart downloads: each can hold ~120 MiB.
var chartSlots = make(chan struct{}, 2)

// UpgradeVersions is what a release's linked source offers, newest first.
type UpgradeVersions struct {
	Deployed string   `json:"deployed"`
	Versions []string `json:"versions"`
}

// UpgradePreviewRequest asks for a review of an upgrade to Version. A nil
// Values means the release's current user values.
type UpgradePreviewRequest struct {
	Version string  `json:"version"`
	Values  *string `json:"values"`
}

// UpgradePreview is the review of an upgrade. Revision is the release
// revision it was made against, to send back as ExpectRevision. Values is
// the YAML of the user values it used.
type UpgradePreview struct {
	FromVersion           string `json:"fromVersion"`
	ToVersion             string `json:"toVersion"`
	Revision              int    `json:"revision"`
	Values                string `json:"values"`
	ValuesDiff            string `json:"valuesDiff"`
	ValuesDiffTruncated   bool   `json:"valuesDiffTruncated"`
	ManifestDiff          string `json:"manifestDiff"`
	ManifestDiffTruncated bool   `json:"manifestDiffTruncated"`
	Changelog             string `json:"changelog"`
	Home                  string `json:"home"`
}

// UpgradeRequest applies a reviewed upgrade. Values is the full user values
// YAML (empty means none: the chart's defaults).
type UpgradeRequest struct {
	Version        string `json:"version"`
	Values         string `json:"values"`
	ExpectRevision int    `json:"expectRevision"`
}

// WriteAccepted answers a started write with the revision it replaces; the
// client polls the release until its revision passes this one.
type WriteAccepted struct {
	Revision int `json:"revision"`
}

// releaseOps is the Helm SDK over one request's impersonating REST config.
// Revision 0 means the latest.
type releaseOps interface {
	current(ctx context.Context, name string, revision int) (*releasev1.Release, error)
	dryRunUpgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any) (*releasev1.Release, error)
	upgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any) error
	rollback(ctx context.Context, name string, revision int) error
}

// sdkOps is releaseOps over one action.Configuration, never shared across requests.
type sdkOps struct {
	cfg       *action.Configuration
	namespace string
}

func newSDKOps(cfg *rest.Config, namespace string, logger *slog.Logger) (releaseOps, error) {
	ac, err := newActionConfig(cfg, namespace, logger)
	if err != nil {
		return nil, err
	}
	return &sdkOps{cfg: ac, namespace: namespace}, nil
}

func asV1(r release.Releaser, err error) (*releasev1.Release, error) {
	if err != nil {
		return nil, err
	}
	rel, ok := r.(*releasev1.Release)
	if !ok {
		return nil, fmt.Errorf("unsupported release type %T", r)
	}
	return rel, nil
}

func (o *sdkOps) current(_ context.Context, name string, revision int) (*releasev1.Release, error) {
	g := action.NewGet(o.cfg)
	g.Version = revision
	return asV1(g.Run(name))
}

func (o *sdkOps) newUpgrade() *action.Upgrade {
	u := action.NewUpgrade(o.cfg)
	u.Namespace = o.namespace
	u.ResetValues = true // the new chart's defaults under the reviewed values, never ReuseValues
	u.ServerSideApply = "auto"
	return u
}

func (o *sdkOps) dryRunUpgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any) (*releasev1.Release, error) {
	u := o.newUpgrade()
	u.DryRunStrategy = action.DryRunServer
	return asV1(u.RunWithContext(ctx, name, ch, vals))
}

func (o *sdkOps) upgrade(ctx context.Context, name string, ch chart.Charter, vals map[string]any) error {
	u := o.newUpgrade()
	u.WaitStrategy, u.Timeout, u.MaxHistory = kube.StatusWatcherStrategy, sdkWaitTimeout, maxHistory
	_, err := u.RunWithContext(ctx, name, ch, vals)
	return err
}

func (o *sdkOps) rollback(_ context.Context, name string, revision int) error {
	rb := action.NewRollback(o.cfg)
	rb.Version, rb.ServerSideApply = revision, "auto"
	rb.WaitStrategy, rb.Timeout, rb.MaxHistory = kube.StatusWatcherStrategy, sdkWaitTimeout, maxHistory
	return rb.Run(name)
}

// beginWrite reads the release in the URL as the user and decodes the
// request body into body, writing any refusal itself. It is the common start
// of every upgrade and rollback handler.
func (h *Handler) beginWrite(w http.ResponseWriter, r *http.Request, body any) (*auth.User, string, *ReleaseDetail, bool) {
	if h.restCfg == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "Helm upgrade and rollback are not available", "")
		return nil, "", nil, false
	}
	user, clusterID, d, ok := h.readReleaseAsUser(w, r)
	if !ok || !requireKubeUser(w, user) {
		return nil, "", nil, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWriteBody)).Decode(body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return nil, "", nil, false
	}
	return user, clusterID, d, true
}

// opsFor builds the Helm SDK for this request, acting as user on clusterID.
func (h *Handler) opsFor(w http.ResponseWriter, r *http.Request, user *auth.User, clusterID, namespace string) (releaseOps, bool) {
	cfg, err := h.restCfg.RESTConfigForCluster(r.Context(), clusterID, user.KubernetesUsername, user.KubernetesGroups)
	if err != nil {
		httputil.WriteTargetError(w, err)
		return nil, false
	}
	ops, err := h.newOps(cfg, namespace)
	if err != nil {
		h.logger.Warn("helm SDK setup failed", "cluster", clusterID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "Helm could not be set up for this cluster", "")
		return nil, false
	}
	return ops, true
}

// writeSDKError answers a failed SDK call with fixed text, logging the error.
func (h *Handler) writeSDKError(w http.ResponseWriter, clusterID, what string, err error) {
	if errors.Is(err, driver.ErrReleaseNotFound) || errors.Is(err, driver.ErrNoDeployedReleases) {
		httputil.WriteError(w, http.StatusNotFound, "Helm release not found", "")
		return
	}
	h.logger.Warn("helm SDK call failed", "op", what, "cluster", clusterID, "error", err)
	httputil.WriteError(w, http.StatusInternalServerError, what+" failed", "")
}

// sourceLink returns d's linked chart source, or answers 409 no_source.
func (h *Handler) sourceLink(w http.ResponseWriter, r *http.Request, clusterID string, d *ReleaseDetail) (*Link, bool) {
	k := ReleaseKey{clusterID, d.Namespace, d.Name}
	tr, err := h.store.Tracking(r.Context(), clusterID, []ReleaseKey{k})
	if err != nil {
		h.logger.Warn("helm source read failed", "cluster", clusterID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to read the release source", "")
		return nil, false
	}
	if tr[k].Link == nil {
		httputil.WriteErrorWithReason(w, http.StatusConflict, "Link this release to a chart source first", "no_source", nil)
		return nil, false
	}
	return tr[k].Link, true
}

// downloadChart fetches chartName at version from link, at most
// cap(chartSlots) at a time, answering a failure with fixed text.
func (h *Handler) downloadChart(w http.ResponseWriter, ctx context.Context, link *Link, chartName, version string) (chart.Charter, bool) {
	select {
	case chartSlots <- struct{}{}:
	case <-ctx.Done():
		httputil.WriteError(w, http.StatusServiceUnavailable, "Too many chart downloads in progress; try again", "")
		return nil, false
	}
	ch, err := h.fetchChart(ctx, link, chartName, version)
	<-chartSlots
	if err == nil {
		return ch, true
	}
	status, msg := http.StatusUnprocessableEntity, ""
	switch {
	case errors.Is(err, ErrOCIUnsupported):
		msg = "OCI charts are not supported yet"
	case errors.Is(err, errChartNotInSource):
		msg = "The source does not offer this version"
	case errors.Is(err, errChartMismatch):
		msg = "The source served a different chart than requested"
	case errors.Is(err, errChartTooLarge):
		msg = "The chart is too large"
	case errors.Is(err, errChartUnreadable):
		msg = "The chart source returned a chart that could not be used"
	case errors.Is(err, ErrUnreachable):
		status, msg = http.StatusBadGateway, "Chart source unreachable"
	default: // a refused address, an index fault, a timeout
		status, msg = http.StatusBadGateway, "Chart source could not be read"
	}
	h.logger.Info("helm chart download failed", "source", link.Ref, "chart", chartName, "version", version, "error", err)
	httputil.WriteError(w, status, msg, "")
	return nil, false
}

func chartMeta(ch chart.Charter) *chartv2.Metadata {
	if c, ok := ch.(*chartv2.Chart); ok && c.Metadata != nil {
		return c.Metadata
	}
	return &chartv2.Metadata{}
}

// newestFirst orders the semantic versions of available newest first,
// skipping prereleases unless deployed is one, as Latest does.
func newestFirst(deployed string, available []string) []string {
	cur, err := semver.NewVersion(deployed)
	pre := err == nil && cur.Prerelease() != ""
	type pv struct {
		s string
		v *semver.Version
	}
	var vs []pv
	for _, a := range available {
		if v, err := semver.NewVersion(a); err == nil && (pre || v.Prerelease() == "") {
			vs = append(vs, pv{a, v})
		}
	}
	sort.SliceStable(vs, func(i, j int) bool { return vs[i].v.GreaterThan(vs[j].v) })
	out := make([]string, len(vs))
	for i, p := range vs {
		out[i] = p.s
	}
	return out
}

// HandleVersions serves GET /helm/releases/{namespace}/{name}/versions.
func (h *Handler) HandleVersions(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w) {
		return
	}
	_, clusterID, d, ok := h.readReleaseAsUser(w, r)
	if !ok {
		return
	}
	link, ok := h.sourceLink(w, r, clusterID, d)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), fetchTimeout)
	defer cancel()
	var versions []string
	var err error
	switch link.Kind {
	case SourceArtifactHub:
		if h.ah == nil {
			httputil.WriteError(w, http.StatusServiceUnavailable, "Artifact Hub is not available", "")
			return
		}
		var p *AHPackage
		if p, err = h.ah.Package(ctx, link.Ref); err == nil {
			versions = p.Versions
		}
	default:
		versions, err = RepoVersions(ctx, link.Ref, d.Chart)
	}
	switch {
	case errors.Is(err, ErrUnreachable):
		httputil.WriteError(w, http.StatusBadGateway, "Chart source unreachable", "")
		return
	case err != nil:
		h.logger.Info("helm source versions read failed", "source", link.Ref, "error", err)
		httputil.WriteError(w, http.StatusBadGateway, "Chart source could not be read", "")
		return
	}
	httputil.WriteData(w, UpgradeVersions{Deployed: d.ChartVersion, Versions: newestFirst(d.ChartVersion, versions)})
}

// HandleUpgradePreview serves POST /helm/releases/{namespace}/{name}/upgrade/preview.
func (h *Handler) HandleUpgradePreview(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w) {
		return
	}
	var body UpgradePreviewRequest
	user, clusterID, d, ok := h.beginWrite(w, r, &body)
	if !ok || !previewGuard(w, d) {
		return
	}
	var overrides map[string]any
	if body.Values != nil {
		var err error
		if overrides, err = parseValues(*body.Values); err != nil {
			writeInvalidValues(w, err)
			return
		}
	}
	if body.Version == "" {
		httputil.WriteError(w, http.StatusBadRequest, "version is required", "")
		return
	}
	link, ok := h.sourceLink(w, r, clusterID, d)
	if !ok {
		return
	}
	ops, ok := h.opsFor(w, r, user, clusterID, d.Namespace)
	if !ok {
		return
	}
	ctx := r.Context()
	cur, err := ops.current(ctx, d.Name, 0)
	if err != nil {
		h.writeSDKError(w, clusterID, "Upgrade preview", err)
		return
	}
	if overrides == nil {
		if overrides = cur.Config; overrides == nil {
			overrides = map[string]any{}
		}
	}
	ch, ok := h.downloadChart(w, ctx, link, d.Chart, body.Version)
	if !ok {
		return
	}
	dry, err := ops.dryRunUpgrade(ctx, d.Name, ch, overrides)
	if err != nil {
		h.writeSDKError(w, clusterID, "Upgrade preview", err)
		return
	}

	meta := chartMeta(ch)
	values, _ := sigsyaml.Marshal(overrides)
	from, to := fmt.Sprintf("revision %d (%s)", d.Revision, d.ChartVersion), "version "+meta.Version
	p := UpgradePreview{
		FromVersion: d.ChartVersion, ToVersion: meta.Version, Revision: d.Revision,
		Values: string(values), Home: meta.Home,
		Changelog: strings.ToValidUTF8(truncate(meta.Annotations["artifacthub.io/changes"], maxChangelog), ""),
	}
	var curChart chart.Charter = cur.Chart
	if cur.Chart == nil {
		curChart = &chartv2.Chart{}
	}
	p.ValuesDiff, p.ValuesDiffTruncated = unifiedDiff(valuesYAML(curChart, cur.Config), valuesYAML(ch, overrides), "values "+from, "values "+to)
	p.ManifestDiff, p.ManifestDiffTruncated = unifiedDiff(maskSecrets(cur.Manifest), maskSecrets(dry.Manifest), "manifest "+from, "manifest "+to)
	h.auditEntry(ctx, r.RemoteAddr, user, clusterID, audit.ActionHelmValuesReveal, d, "upgrade preview "+d.ChartVersion+" -> "+meta.Version, audit.ResultSuccess)
	httputil.WriteData(w, p)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// HandleUpgrade serves POST /helm/releases/{namespace}/{name}/upgrade. It
// checks and downloads everything it can before answering 202, then runs
// the upgrade in the background.
func (h *Handler) HandleUpgrade(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w) {
		return
	}
	var body UpgradeRequest
	user, clusterID, d, ok := h.beginWrite(w, r, &body)
	if !ok || !h.writeGuard(w, d, clusterID, body.ExpectRevision) {
		return
	}
	vals, err := parseValues(body.Values)
	if err != nil {
		writeInvalidValues(w, err)
		return
	}
	if body.Version == "" {
		httputil.WriteError(w, http.StatusBadRequest, "version is required", "")
		return
	}
	link, ok := h.sourceLink(w, r, clusterID, d)
	if !ok {
		return
	}
	ops, ok := h.opsFor(w, r, user, clusterID, d.Namespace)
	if !ok {
		return
	}
	ch, ok := h.downloadChart(w, r.Context(), link, d.Chart, body.Version)
	if !ok {
		return
	}
	detail := d.ChartVersion + " -> " + chartMeta(ch).Version
	h.runAsync(r, user, clusterID, audit.ActionHelmUpgrade, d, detail, func(ctx context.Context) error {
		return ops.upgrade(ctx, d.Name, ch, vals)
	})
	httputil.WriteJSON(w, http.StatusAccepted, api.Response{Data: WriteAccepted{Revision: d.Revision}})
}
