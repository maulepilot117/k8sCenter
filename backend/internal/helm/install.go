package helm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"helm.sh/helm/v4/pkg/chart"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
)

const (
	// maxChartVersions bounds the versions a chart source lists.
	maxChartVersions = 200
	// maxReleaseName is Helm's own limit: release names go into object names.
	maxReleaseName = 53
	// maxSourceBody bounds a versions or defaults request body.
	maxSourceBody = 8 << 10
)

// chartNamePattern is a chart name: it is appended to an OCI namespace and
// looked up in a repository index, so it carries no path separators.
var chartNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,249}$`)

// ChartSource is where an install takes its chart from: a link's kind and
// ref, and the chart's name there.
type ChartSource struct {
	Kind  SourceKind `json:"kind"`
	Ref   string     `json:"ref"`
	Chart string     `json:"chart"`
}

func (s ChartSource) link() *Link { return &Link{Kind: s.Kind, Ref: s.Ref, Chart: s.Chart} }

// sourceError is a refused source, with the status and fixed text to answer.
type sourceError struct {
	status int
	msg    string
}

func (e *sourceError) Error() string { return e.msg }

func writeSourceError(w http.ResponseWriter, err error) {
	var se *sourceError
	if !errors.As(err, &se) {
		se = &sourceError{http.StatusInternalServerError, "failed to check the chart source"}
	}
	httputil.WriteError(w, se.status, se.msg, "")
}

// validateSource checks s's kind and ref as a link to it is checked, and
// makes a repository ref canonical. Its error is a *sourceError.
func (h *Handler) validateSource(ctx context.Context, s *ChartSource) error {
	switch s.Kind {
	case SourceRepo:
		if err := ValidateRepoURL(ctx, s.Ref); errors.Is(err, ErrRepoURLNotAllowed) {
			h.logger.Info("helm repository URL refused", "error", err)
			return &sourceError{http.StatusBadRequest, ErrRepoURLNotAllowed.Error()}
		} else if errors.Is(err, ErrUnreachable) {
			h.logger.Info("helm repository lookup failed", "error", err)
			return &sourceError{http.StatusBadGateway, msgSourceUnreachable}
		} else if err != nil { // a shape error: it names only what the user typed
			return &sourceError{http.StatusBadRequest, err.Error()}
		}
	case SourceArtifactHub:
		if !ahRefPattern.MatchString(s.Ref) {
			return &sourceError{http.StatusBadRequest, "Artifact Hub ref must be repository/package"}
		}
		if h.ah == nil {
			return &sourceError{http.StatusServiceUnavailable, "Artifact Hub is not available"}
		}
		// The package must exist; a manual pick need not carry the deployed version.
		if _, err := h.ah.Package(ctx, s.Ref); errors.Is(err, ErrUnreachable) {
			return &sourceError{http.StatusBadGateway, "Artifact Hub unreachable"}
		} else if err != nil {
			return &sourceError{http.StatusBadRequest, "Artifact Hub has no package " + s.Ref}
		}
	case SourceRepository:
		id, err := strconv.ParseInt(s.Ref, 10, 64)
		if err == nil && h.repos != nil {
			_, _, err = h.repos.Get(ctx, id)
		} else if err == nil {
			err = ErrRepoNotFound
		}
		var numErr *strconv.NumError
		if errors.Is(err, ErrRepoNotFound) || errors.As(err, &numErr) {
			return &sourceError{http.StatusBadRequest, msgUnknownRepo}
		} else if err != nil {
			h.logger.Warn("helm repository read failed", "error", err)
			return &sourceError{http.StatusInternalServerError, "failed to read the repository"}
		}
		s.Ref = strconv.FormatInt(id, 10) // canonical, so a repository delete drops the link
	case SourceOCI:
		if err := validateOCIRef(ctx, s.Ref); errors.Is(err, ErrRepoURLNotAllowed) {
			h.logger.Info("helm OCI reference refused", "error", err)
			return &sourceError{http.StatusBadRequest, msgRepoAddress}
		} else if errors.Is(err, ErrUnreachable) {
			h.logger.Info("helm OCI registry lookup failed", "error", err)
			return &sourceError{http.StatusBadGateway, msgSourceUnreachable}
		} else if err != nil {
			return &sourceError{http.StatusBadRequest, err.Error()}
		}
	default:
		return &sourceError{http.StatusBadRequest, `source kind must be "artifacthub", "repo", "repository" or "oci"`}
	}
	return nil
}

// checkSource validates an install's source and its chart name, writing any refusal.
func (h *Handler) checkSource(w http.ResponseWriter, ctx context.Context, s *ChartSource) bool {
	if !chartNamePattern.MatchString(s.Chart) {
		httputil.WriteError(w, http.StatusBadRequest, "chart must be a chart name", "")
		return false
	}
	if err := h.validateSource(ctx, s); err != nil {
		writeSourceError(w, err)
		return false
	}
	return true
}

// writeVersionsError answers a failed read of a source's versions.
func (h *Handler) writeVersionsError(w http.ResponseWriter, ref string, err error) {
	switch {
	case errors.Is(err, errNoArtifactHub):
		httputil.WriteError(w, http.StatusServiceUnavailable, "Artifact Hub is not available", "")
	case errors.Is(err, errRepoGone):
		httputil.WriteError(w, http.StatusUnprocessableEntity, "The linked repository was removed", "")
	case errors.Is(err, ErrUnreachable):
		h.logger.Info("helm source unreachable", "source", ref, "error", err)
		httputil.WriteError(w, http.StatusBadGateway, msgSourceUnreachable, "")
	default:
		h.logger.Info("helm source versions read failed", "source", ref, "error", err)
		httputil.WriteError(w, http.StatusBadGateway, "Chart source could not be read", "")
	}
}

// decodeSourceRequest reads a versions or defaults request body into body,
// whose source is src, and checks the source. A signed-in user is enough:
// nothing here touches a cluster.
func (h *Handler) decodeSourceRequest(w http.ResponseWriter, r *http.Request, body any, src *ChartSource) bool {
	if _, ok := httputil.RequireUser(w, r); !ok {
		return false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSourceBody)).Decode(body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return false
	}
	return h.checkSource(w, r.Context(), src)
}

// ChartVersions is what a chart source offers, newest first.
type ChartVersions struct {
	Versions []string `json:"versions"`
}

// HandleChartVersions serves POST /helm/charts/versions with {source}.
func (h *Handler) HandleChartVersions(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Source ChartSource `json:"source"`
	}
	ctx, cancel := context.WithTimeout(r.Context(), fetchTimeout)
	defer cancel()
	r = r.WithContext(ctx)
	if !h.decodeSourceRequest(w, r, &body, &body.Source) {
		return
	}
	var versions []string
	src, err := h.resolve(ctx, body.Source.Kind, body.Source.Ref)
	if err == nil {
		versions, err = src.versions(ctx, body.Source.Chart)
	}
	if err != nil {
		h.writeVersionsError(w, body.Source.Ref, err)
		return
	}
	out := newestFirst("", versions)
	httputil.WriteData(w, ChartVersions{Versions: out[:min(len(out), maxChartVersions)]})
}

// ChartDefaults is a chart's own values.yaml and what describes it.
type ChartDefaults struct {
	Values      string `json:"values"`
	ChartDigest string `json:"chartDigest"`
	Description string `json:"description"`
	Home        string `json:"home"`
}

// chartValuesText is ch's values.yaml as the chart ships it, comments
// included, or its default values as YAML when the file is not kept.
func chartValuesText(ch chart.Charter) string {
	c, ok := ch.(*chartv2.Chart)
	if !ok {
		return ""
	}
	for _, f := range c.Raw {
		if f != nil && f.Name == "values.yaml" {
			return strings.ToValidUTF8(string(f.Data), "")
		}
	}
	if len(c.Values) == 0 {
		return ""
	}
	b, _ := sigsyaml.Marshal(c.Values)
	return string(b)
}

// HandleChartDefaults serves POST /helm/charts/defaults with {source, version}.
func (h *Handler) HandleChartDefaults(w http.ResponseWriter, r *http.Request) {
	r, cancel := preAccept(r)
	defer cancel()
	var body struct {
		Source  ChartSource `json:"source"`
		Version string      `json:"version"`
	}
	if !h.decodeSourceRequest(w, r, &body, &body.Source) {
		return
	}
	if body.Version == "" {
		httputil.WriteError(w, http.StatusBadRequest, "version is required", "")
		return
	}
	ch, digest, ok := h.downloadChart(w, r.Context(), body.Source.link(), body.Source.Chart, body.Version)
	if !ok {
		return
	}
	values := chartValuesText(ch)
	if len(values) > maxValuesBytes {
		httputil.WriteError(w, http.StatusUnprocessableEntity, "The chart's default values are too large to edit here", "")
		return
	}
	meta := chartMeta(ch)
	httputil.WriteData(w, ChartDefaults{Values: values, ChartDigest: digest, Description: meta.Description, Home: meta.Home})
}

// InstallRequest installs Source's chart at Version as Name in Namespace
// with Values (empty means the chart's defaults). ChartDigest is the
// preview's, and is not read by the preview itself.
type InstallRequest struct {
	Namespace   string      `json:"namespace"`
	Name        string      `json:"name"`
	Source      ChartSource `json:"source"`
	Version     string      `json:"version"`
	Values      string      `json:"values"`
	ChartDigest string      `json:"chartDigest,omitempty"`
}

// InstallPreview is the server dry-run of an install, Secret data masked.
type InstallPreview struct {
	Manifest          string `json:"manifest"`
	ManifestTruncated bool   `json:"manifestTruncated"`
	Notes             string `json:"notes"`
	ChartDigest       string `json:"chartDigest"`
}

// beginInstall decodes and checks what an install preview and an install
// share, writing any refusal itself.
func (h *Handler) beginInstall(w http.ResponseWriter, r *http.Request) (*auth.User, string, *InstallRequest, map[string]any, bool) {
	if h.restCfg == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "Helm install is not available", "")
		return nil, "", nil, nil, false
	}
	user, ok := httputil.RequireUser(w, r)
	if !ok || !requireKubeUser(w, user) {
		return nil, "", nil, nil, false
	}
	var body InstallRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWriteBody)).Decode(&body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return nil, "", nil, nil, false
	}
	if len(validation.IsDNS1123Label(body.Namespace)) > 0 {
		httputil.WriteError(w, http.StatusBadRequest, "namespace is not valid", "")
		return nil, "", nil, nil, false
	}
	if len(validation.IsDNS1123Label(body.Name)) > 0 || len(body.Name) > maxReleaseName {
		httputil.WriteError(w, http.StatusBadRequest, "The release name must be at most 53 lowercase letters, digits and dashes, starting and ending with a letter or digit", "")
		return nil, "", nil, nil, false
	}
	vals, err := parseValues(body.Values)
	if err != nil {
		writeInvalidValues(w, err)
		return nil, "", nil, nil, false
	}
	if body.Version == "" {
		httputil.WriteError(w, http.StatusBadRequest, "version is required", "")
		return nil, "", nil, nil, false
	}
	if !h.checkSource(w, r.Context(), &body.Source) {
		return nil, "", nil, nil, false
	}
	return user, middleware.ClusterIDFromContext(r.Context()), &body, vals, true
}

// namespaceExists reads namespace as the user, refusing one that does not
// exist: an install never creates it, and Helm's dry-run would not notice.
// A user who may not read namespaces is let through for Helm to answer.
func (h *Handler) namespaceExists(w http.ResponseWriter, ctx context.Context, user *auth.User, clusterID, namespace string) bool {
	client, err := h.clients.ClientForCluster(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups)
	if err != nil {
		httputil.WriteTargetError(w, err)
		return false
	}
	_, err = client.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	switch {
	case err == nil, apierrors.IsForbidden(err):
		return true
	case apierrors.IsNotFound(err):
		httputil.WriteErrorWithReason(w, http.StatusUnprocessableEntity, "Namespace "+namespace+" does not exist", "namespace_not_found", nil)
	case timedOut(ctx):
		writeClusterTimeout(w)
	default:
		h.logger.Warn("helm install namespace read failed", "cluster", clusterID, "error", err)
		httputil.WriteRemoteError(w, err)
	}
	return false
}

// nameFree reads name through ops and refuses it when a release holds it.
func (h *Handler) nameFree(w http.ResponseWriter, ctx context.Context, ops releaseOps, clusterID, name string) bool {
	_, err := ops.current(ctx, name, 0)
	switch {
	case err == nil:
		httputil.WriteErrorWithReason(w, http.StatusConflict, "A release with this name already exists in this namespace", "release_exists", nil)
	case errors.Is(err, driver.ErrReleaseNotFound):
		return true
	default:
		h.writeSDKError(w, ctx, clusterID, "Install", err)
	}
	return false
}

// HandleInstallPreview serves POST /helm/install/preview.
func (h *Handler) HandleInstallPreview(w http.ResponseWriter, r *http.Request) {
	r, cancel := preAccept(r)
	defer cancel()
	user, clusterID, body, vals, ok := h.beginInstall(w, r)
	if !ok {
		return
	}
	ops, ok := h.opsFor(w, r, user, clusterID, body.Namespace)
	ctx := r.Context()
	if !ok || !h.namespaceExists(w, ctx, user, clusterID, body.Namespace) || !h.nameFree(w, ctx, ops, clusterID, body.Name) {
		return
	}
	ch, digest, ok := h.downloadChart(w, ctx, body.Source.link(), body.Source.Chart, body.Version)
	if !ok {
		return
	}
	dry, err := ops.dryRunInstall(ctx, body.Name, ch, vals)
	if err != nil {
		h.writeSDKError(w, ctx, clusterID, "Install preview", err)
		return
	}
	p := InstallPreview{ChartDigest: digest}
	// Hooks run too, so the preview shows them, laid out as helm template does.
	var m strings.Builder
	m.WriteString(dry.Manifest)
	for _, hk := range dry.Hooks {
		if hk != nil {
			fmt.Fprintf(&m, "\n---\n# Source: %s\n%s", hk.Path, hk.Manifest)
		}
	}
	p.Manifest, p.ManifestTruncated = cutLines(maskSecrets(m.String()), maxDiffBytes)
	// NOTES is free text, which maskSecrets (YAML Secrets only) cannot mask.
	if dry.Info != nil {
		p.Notes = strings.ToValidUTF8(truncate(dry.Info.Notes, maxChangelog), "")
	}
	httputil.WriteData(w, p)
}

// HandleInstall serves POST /helm/install. It checks and downloads
// everything it can before answering 202, then installs in the background.
func (h *Handler) HandleInstall(w http.ResponseWriter, r *http.Request) {
	r, cancel := preAccept(r)
	defer cancel()
	user, clusterID, body, vals, ok := h.beginInstall(w, r)
	if !ok {
		return
	}
	if body.ChartDigest == "" {
		httputil.WriteError(w, http.StatusBadRequest, "chartDigest is required", "")
		return
	}
	ctx := r.Context()
	if !h.canWriteStorage(w, ctx, user, clusterID, body.Namespace, storageWriteVerbs()) {
		return
	}
	ops, ok := h.opsFor(w, r, user, clusterID, body.Namespace)
	if !ok || !h.namespaceExists(w, ctx, user, clusterID, body.Namespace) || !h.nameFree(w, ctx, ops, clusterID, body.Name) {
		return
	}
	ch, digest, ok := h.downloadChart(w, ctx, body.Source.link(), body.Source.Chart, body.Version)
	if !ok {
		return
	}
	if digest != body.ChartDigest {
		httputil.WriteErrorWithReason(w, http.StatusConflict, "The source now serves a different chart for this version; preview again", "chart_changed", nil)
		return
	}
	d := &ReleaseDetail{ReleaseSummary: ReleaseSummary{Namespace: body.Namespace, Name: body.Name}}
	h.startWrite(w, r, user, clusterID, "install", audit.ActionHelmInstall, d, body.Source.Chart+" "+body.Version, func(ctx context.Context) error {
		// Helm refuses a name taken since nameFree ran, so no recheck here.
		if err := ops.install(ctx, body.Name, ch, vals); err != nil {
			return err
		}
		h.recordInstalled(ctx, ops, user, clusterID, body)
		return nil
	})
}

// recordInstalled records a release just installed and links it to the
// source it came from. A failure is logged, never the install's.
func (h *Handler) recordInstalled(ctx context.Context, ops releaseOps, user *auth.User, clusterID string, req *InstallRequest) {
	if h.store == nil {
		return
	}
	k := ReleaseKey{clusterID, req.Namespace, req.Name}
	rel, err := ops.current(ctx, req.Name, 0)
	if err != nil {
		h.logger.Warn("helm installed release not read", "cluster", clusterID, "namespace", req.Namespace, "release", req.Name, "error", err)
		return
	}
	if ok, _ := upsertReleases(ctx, h.store, h.logger, clusterID, []ReleaseSummary{summaryOf(rel)}); !ok {
		return
	}
	link := req.Source.link()
	link.Method, link.LinkedBy = LinkInstalled, user.Username
	lctx, cancel := recordCtx(ctx)
	defer cancel()
	if err := h.store.ReplaceLink(lctx, k, link); err != nil {
		h.logger.Warn("helm installed release not linked", "cluster", clusterID, "namespace", req.Namespace, "release", req.Name, "error", err)
		return
	}
	if h.checker != nil {
		h.checker.TriggerOne(k)
	}
}

// summaryOf is the summary of a release the SDK read, as summarize builds
// one from storage.
func summaryOf(rel *releasev1.Release) ReleaseSummary {
	out := ReleaseSummary{Name: rel.Name, Namespace: rel.Namespace, Revision: rel.Version, ApplyMethod: rel.ApplyMethod}
	if rel.Info != nil {
		out.Status, out.Updated = string(rel.Info.Status), rel.Info.LastDeployed
	}
	if out.ApplyMethod == "" {
		out.ApplyMethod = "csa"
	}
	if rel.Chart != nil && rel.Chart.Metadata != nil {
		m := rel.Chart.Metadata
		out.Chart, out.ChartVersion, out.AppVersion, out.Icon = m.Name, m.Version, m.AppVersion, m.Icon
		out.Match = MatchMeta{Home: m.Home, Sources: m.Sources}
		for _, mt := range m.Maintainers {
			out.Match.Maintainers = append(out.Match.Maintainers, mt.Name)
		}
	}
	return out
}
