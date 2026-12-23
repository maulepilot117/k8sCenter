package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	"helm.sh/helm/v4/pkg/chart"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/storage/driver"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
)

const (
	// maxWriteBody bounds an upgrade or rollback request body; values inside
	// it are bounded again by parseValues once decoded.
	maxWriteBody = 4 << 20
	// maxChangelog bounds the chart's artifacthub.io/changes text sent back.
	maxChangelog = 8 << 10
	// maxRefusal bounds a chart's refusal message sent back.
	maxRefusal = 4 << 10
)

// chartSlots bounds concurrent chart downloads: each can hold ~52 MiB (the
// 20 MiB archive and up to 32 MiB expanded), inside the default pod limit.
var chartSlots = make(chan struct{}, 1)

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
	// ChartDigest is the sha256 of the chart archive reviewed, to send back.
	ChartDigest string `json:"chartDigest"`
}

// UpgradeRequest applies a reviewed upgrade. Values is the full user values
// YAML (empty means none: the chart's defaults). ChartDigest is the preview's:
// the apply refuses a source that now serves other bytes for Version.
type UpgradeRequest struct {
	Version        string `json:"version"`
	Values         string `json:"values"`
	ExpectRevision int    `json:"expectRevision"`
	ChartDigest    string `json:"chartDigest"`
}

// WriteAccepted answers a started write with the revision it replaces; the
// client polls the release until its revision passes this one.
type WriteAccepted struct {
	Revision int `json:"revision"`
}

// beginWrite reads the release in the URL as the user and decodes the
// request body into body, writing any refusal itself. It is the common start
// of every upgrade and rollback handler.
func (h *Handler) beginWrite(w http.ResponseWriter, r *http.Request, body any) (*auth.User, string, *ReleaseDetail, bool) {
	if h.restCfg == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "Helm changes are not available", "")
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

// chartRefusal is the message a chart's own fail or required call wrote for
// its user, or "", and where in the chart it was. Helm reports those two, and
// no other render error, as "execution error at (template:line): message".
func chartRefusal(err error) (at, msg string) {
	_, rest, _ := strings.Cut(err.Error(), "execution error at (")
	at, msg, _ = strings.Cut(rest, "): ")
	return at, truncate(strings.TrimSpace(msg), maxRefusal)
}

// loggable is err without the text of a chart's refusal, which can quote a
// secret value.
func loggable(err error) error {
	if at, msg := chartRefusal(err); msg != "" {
		return fmt.Errorf("the chart refused to render at %s", at)
	}
	return err
}

// writeChartRefusal answers err, a chart's refusal to render, with its message msg.
func (h *Handler) writeChartRefusal(w http.ResponseWriter, clusterID, what string, err error, msg string, extra map[string]any) {
	h.logger.Info("helm chart refused to render", "op", what, "cluster", clusterID, "error", loggable(err))
	httputil.WriteErrorWithReason(w, http.StatusUnprocessableEntity, "The chart refused these values or this cluster: "+msg, "chart_refused", extra)
}

// writeSDKError answers a failed SDK call with fixed text, logging the error.
// Only a chart's own refusal is passed on.
func (h *Handler) writeSDKError(w http.ResponseWriter, ctx context.Context, clusterID, what string, err error) {
	if timedOut(ctx) {
		writeClusterTimeout(w)
		return
	}
	if errors.Is(err, driver.ErrReleaseNotFound) || errors.Is(err, driver.ErrNoDeployedReleases) {
		httputil.WriteError(w, http.StatusNotFound, "Helm release not found", "")
		return
	}
	if _, msg := chartRefusal(err); msg != "" {
		h.writeChartRefusal(w, clusterID, what, err, msg, nil)
		return
	}
	h.logger.Warn("helm SDK call failed", "op", what, "cluster", clusterID, "error", err)
	httputil.WriteError(w, http.StatusInternalServerError, what+" failed", "")
}

// sourceLink returns d's linked chart source, or answers 409 no_source.
func (h *Handler) sourceLink(w http.ResponseWriter, r *http.Request, clusterID string, d *ReleaseDetail) (*Link, bool) {
	k := ReleaseKey{clusterID, d.Namespace, d.Name}
	tr, err := h.store.Tracking(r.Context(), clusterID, []ReleaseKey{k})
	if err != nil && timedOut(r.Context()) {
		writeSourceTimeout(w)
		return nil, false
	}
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
// cap(chartSlots) at a time, answering a failure with fixed text. It returns
// the chart and the sha256 of its archive.
func (h *Handler) downloadChart(w http.ResponseWriter, ctx context.Context, link *Link, chartName, version string) (chart.Charter, string, bool) {
	select {
	case chartSlots <- struct{}{}:
	case <-ctx.Done():
		httputil.WriteErrorWithReason(w, http.StatusServiceUnavailable, "Too many chart downloads in progress; try again", "chart_slots_busy", nil)
		return nil, "", false
	}
	ch, digest, err := h.fetchChart(ctx, link, chartName, version)
	<-chartSlots
	if err == nil {
		return ch, digest, true
	}
	if timedOut(ctx) {
		h.logger.Info("helm chart download timed out", "source", link.Ref, "chart", chartName, "version", version, "error", err)
		writeSourceTimeout(w)
		return nil, "", false
	}
	status, msg := http.StatusUnprocessableEntity, ""
	switch {
	case errors.Is(err, errRepoGone):
		msg = "The linked repository was removed"
	case errors.Is(err, errChartNotInSource):
		msg = "The source does not offer this version"
	case errors.Is(err, errChartMismatch):
		msg = "The source served a different chart than requested"
	case errors.Is(err, errChartTooLarge):
		msg = "The chart is too large"
	case errors.Is(err, errChartUnreadable):
		msg = "The chart source returned a chart that could not be used"
	case errors.Is(err, ErrUnreachable):
		status, msg = http.StatusBadGateway, msgSourceUnreachable
	default: // a refused address, an index fault, a timeout
		status, msg = http.StatusBadGateway, "Chart source could not be read"
	}
	h.logger.Info("helm chart download failed", "source", link.Ref, "chart", chartName, "version", version, "error", err)
	httputil.WriteError(w, status, msg, "")
	return nil, "", false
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
	src, err := h.resolve(ctx, link.Kind, link.Ref)
	if err == nil {
		versions, err = src.versions(ctx, d.Chart)
	}
	if err != nil {
		h.writeVersionsError(w, link.Ref, err)
		return
	}
	httputil.WriteData(w, UpgradeVersions{Deployed: d.ChartVersion, Versions: newestFirst(d.ChartVersion, versions)})
}

// HandleUpgradePreview serves POST /helm/releases/{namespace}/{name}/upgrade/preview.
func (h *Handler) HandleUpgradePreview(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w) {
		return
	}
	r, cancel := preAccept(r)
	defer cancel()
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
		h.writeSDKError(w, ctx, clusterID, "Upgrade preview", err)
		return
	}
	if overrides == nil {
		if overrides = cur.Config; overrides == nil {
			overrides = map[string]any{}
		}
	}
	ch, digest, ok := h.downloadChart(w, ctx, link, d.Chart, body.Version)
	if !ok {
		return
	}
	meta := chartMeta(ch)
	values, _ := sigsyaml.Marshal(overrides)
	dry, err := ops.dryRunUpgrade(ctx, d.Name, ch, overrides)
	if err != nil {
		_, msg := chartRefusal(err)
		if msg == "" || timedOut(ctx) {
			h.writeSDKError(w, ctx, clusterID, "Upgrade preview", err)
			return
		}
		// The way past a refusal is often a value, so send them to be edited.
		h.auditEntry(ctx, r.RemoteAddr, user, clusterID, audit.ActionHelmValuesReveal, d, "upgrade preview "+d.ChartVersion+" -> "+meta.Version+" refused by the chart", audit.ResultSuccess)
		h.writeChartRefusal(w, clusterID, "Upgrade preview", err, msg, map[string]any{"values": string(values)})
		return
	}

	// The revision the SDK read and diffed is the one the client may apply over.
	from, to := fmt.Sprintf("revision %d (%s)", cur.Version, d.ChartVersion), "version "+meta.Version
	p := UpgradePreview{
		FromVersion: d.ChartVersion, ToVersion: meta.Version, Revision: cur.Version,
		Values: string(values), Home: meta.Home, ChartDigest: digest,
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

// truncate cuts s to at most n bytes. It copies what it keeps, so the
// original is not held in memory by the part.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(strings.Clone(s[:n]), "")
}

// HandleUpgrade serves POST /helm/releases/{namespace}/{name}/upgrade. It
// checks and downloads everything it can before answering 202, then runs
// the upgrade in the background.
func (h *Handler) HandleUpgrade(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w) {
		return
	}
	r, cancel := preAccept(r)
	defer cancel()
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
	if body.Version == "" || body.ChartDigest == "" {
		httputil.WriteError(w, http.StatusBadRequest, "version and chartDigest are required", "")
		return
	}
	if !h.canWriteStorage(w, r.Context(), user, clusterID, d.Namespace, storageWriteVerbs()) {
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
	ch, digest, ok := h.downloadChart(w, r.Context(), link, d.Chart, body.Version)
	if !ok {
		return
	}
	if digest != body.ChartDigest {
		httputil.WriteErrorWithReason(w, http.StatusConflict, "The source now serves a different chart for this version; preview again", "chart_changed", nil)
		return
	}
	// The download can take a while: check nothing else changed the release meanwhile.
	if !h.recheck(w, r.Context(), ops, clusterID, d, "Upgrade") {
		return
	}
	detail := d.ChartVersion + " -> " + chartMeta(ch).Version
	h.startWrite(w, r, user, clusterID, "upgrade", audit.ActionHelmUpgrade, d, detail, func(ctx context.Context) error {
		if err := stillAt(ctx, ops, d.Name, d.Revision); err != nil {
			return err
		}
		return ops.upgrade(ctx, d.Name, ch, vals)
	})
}
