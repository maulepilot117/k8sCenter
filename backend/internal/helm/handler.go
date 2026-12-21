package helm

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/go-chi/chi/v5"
	"helm.sh/helm/v4/pkg/chart"
	"helm.sh/helm/v4/pkg/release/common"
	"k8s.io/client-go/rest"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/k8s/remotecache"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/pkg/api"
)

const (
	// readTimeout bounds one release read, every page of the Secret list and
	// every decode included.
	readTimeout = 15 * time.Second
	// recordTimeout bounds recording what a read saw; it never fails the read.
	recordTimeout = 5 * time.Second
	// checkInterval is the process-wide minimum gap between two check-now runs.
	checkInterval = 60 * time.Second
)

var ahRefPattern = regexp.MustCompile(`^[a-z0-9-]+/[a-z0-9-]+$`)

// trackingStore is the part of *Store the handler uses.
type trackingStore interface {
	UpsertSnapshots(ctx context.Context, clusterID string, rels []ReleaseSummary) (bool, error)
	PruneSnapshots(ctx context.Context, clusterID, namespace string, keep []ReleaseSummary, listedAt time.Time) error
	DeleteCluster(ctx context.Context, clusterID string) error
	Tracking(ctx context.Context, clusterID string, keys []ReleaseKey) (map[ReleaseKey]Tracking, error)
	ReplaceLink(ctx context.Context, k ReleaseKey, link *Link) error
}

// artifactHub is the part of *ArtifactHub the handler uses.
type artifactHub interface {
	Search(ctx context.Context, chart string) ([]AHPackage, error)
	Package(ctx context.Context, ref string) (*AHPackage, error)
	ChartURL(ctx context.Context, ref, version string) (string, error)
}

// checkTrigger starts version checks: every release, or one.
type checkTrigger interface {
	Trigger()
	TriggerOne(ReleaseKey)
}

// Handler serves Helm releases of the request's cluster, read as the
// requesting user, local and remote alike.
type Handler struct {
	clients k8s.ClusterClients
	logger  *slog.Logger
	// all caches each identity's all-namespaces list per cluster. A
	// namespaced list is read live, so the cache key stays (cluster, identity).
	all *remotecache.Cache[[]ReleaseSummary]

	store trackingStore // nil without a database: no tracking
	ah    artifactHub   // nil: Artifact Hub search and links unavailable
	repos repoGetter    // nil: no admin repositories; repository links are gone
	// repoAdmin lists and edits admin repositories; nil without a database.
	repoAdmin repoAdmin
	audit     audit.Logger
	checker   checkTrigger  // nil until the version checker runs
	restCfg   RESTConfigs   // nil until wired: no upgrade or rollback
	access    accessChecker // nil until wired: writes refused
	// baseCtx is what background writes derive from (SetBaseContext).
	baseCtx context.Context
	writes  writeLog

	// selfName/selfNamespace name k8sCenter's own release on the local cluster.
	selfName, selfNamespace string
	// Test seams: the Helm SDK over one request's REST config, and the chart download.
	newOps     func(cfg *rest.Config, namespace string) (releaseOps, error)
	fetchChart func(ctx context.Context, link *Link, chartName, version string) (chart.Charter, string, error)

	checkMu   sync.Mutex
	lastCheck time.Time
}

// NewHandler returns a Handler reading releases through clients. st, ah and
// auditLog may be nil.
func NewHandler(clients k8s.ClusterClients, logger *slog.Logger, st *Store, ah *ArtifactHub, auditLog audit.Logger) *Handler {
	h := &Handler{
		clients: clients,
		logger:  logger,
		all:     remotecache.New[[]ReleaseSummary](remotecache.DefaultTTL, remotecache.DefaultMaxEntries, logger),
		audit:   auditLog,
		baseCtx: context.Background(),
	}
	h.fetchChart = h.chartFor
	h.newOps = func(cfg *rest.Config, namespace string) (releaseOps, error) {
		return newSDKOps(cfg, namespace, logger)
	}
	// A typed nil in an interface is not nil; keep the fields truly nil.
	if st != nil {
		h.store = st
	}
	if ah != nil {
		h.ah = ah
	}
	return h
}

// SetChecker wires the background version checker.
func (h *Handler) SetChecker(c checkTrigger) { h.checker = c }

// SetRESTConfigs wires the impersonating REST config source for the Helm SDK.
func (h *Handler) SetRESTConfigs(r RESTConfigs) { h.restCfg = r }

// EvictRemoteCache drops every identity's cached release lists for
// clusterID. Registered as a ClusterRouter evict hook.
func (h *Handler) EvictRemoteCache(clusterID string) {
	h.all.EvictCluster(clusterID)
}

// ForgetCluster deletes the tracking rows of a deleted cluster, so the
// checker stops checking and alerting on its releases. Called on cluster
// delete only (not from the evict hook, which also fires on a credential
// update). A store error is logged.
func (h *Handler) ForgetCluster(ctx context.Context, clusterID string) {
	if h.store == nil {
		return
	}
	ctx, cancel := recordCtx(ctx)
	defer cancel()
	if err := h.store.DeleteCluster(ctx, clusterID); err != nil {
		h.logger.Warn("helm tracking rows of a deleted cluster not removed", "cluster", clusterID, "error", err)
	}
}

// HandleListReleases serves GET /helm/releases[?namespace=].
func (h *Handler) HandleListReleases(w http.ResponseWriter, r *http.Request) {
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	clusterID := middleware.ClusterIDFromContext(ctx)
	client, err := h.clients.ClientForCluster(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups)
	if err != nil {
		httputil.WriteTargetError(w, err)
		return
	}
	read := func(ctx context.Context, namespace string) ([]ReleaseSummary, error) {
		ctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		return ListReleases(ctx, client.CoreV1(), namespace)
	}

	var releases []ReleaseSummary
	if ns := r.URL.Query().Get("namespace"); ns != "" {
		listedAt := time.Now()
		if releases, err = read(ctx, ns); err == nil {
			h.record(ctx, clusterID, ns, releases, listedAt)
		}
	} else {
		releases, err = h.all.Get(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups, func(ctx context.Context) ([]ReleaseSummary, error) {
			listedAt := time.Now()
			rels, err := read(ctx, "")
			if err == nil {
				h.record(ctx, clusterID, "", rels, listedAt)
			}
			return rels, err
		})
	}
	if err != nil {
		h.logger.Warn("helm release list failed", "cluster", clusterID, "error", err)
		httputil.WriteRemoteError(w, err)
		return
	}
	// The cached slice is shared between requests: attach tracking to a copy.
	releases = slices.Clone(releases)
	h.attachTracking(ctx, clusterID, releases)
	httputil.WriteJSON(w, http.StatusOK, api.Response{Data: releases, Metadata: &api.Metadata{Total: len(releases)}})
}

// readReleaseAsUser reads the release named in the URL as the user, writing the
// error response itself when it fails.
func (h *Handler) readReleaseAsUser(w http.ResponseWriter, r *http.Request) (*auth.User, string, *ReleaseDetail, bool) {
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return nil, "", nil, false
	}
	ctx := r.Context()
	clusterID := middleware.ClusterIDFromContext(ctx)
	client, err := h.clients.ClientForCluster(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups)
	if err != nil {
		httputil.WriteTargetError(w, err)
		return nil, "", nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	d, err := GetRelease(ctx, client.CoreV1(), chi.URLParam(r, "namespace"), chi.URLParam(r, "name"))
	switch {
	case errors.Is(err, ErrReleaseNotFound):
		httputil.WriteError(w, http.StatusNotFound, "Helm release not found", "")
		return nil, "", nil, false
	case err != nil:
		h.logger.Warn("helm release read failed", "cluster", clusterID, "error", err)
		httputil.WriteRemoteError(w, err)
		return nil, "", nil, false
	}
	return user, clusterID, d, true
}

// HandleGetRelease serves GET /helm/releases/{namespace}/{name}.
func (h *Handler) HandleGetRelease(w http.ResponseWriter, r *http.Request) {
	user, clusterID, d, ok := h.readReleaseAsUser(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	// Scope objects that name no namespace from the target's own schema.
	if ts, err := h.clients.TargetSchemaFor(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups); err == nil {
		scopeRefs(ts.Mapper, d.Namespace, d.Resources)
	} else {
		h.logger.Debug("helm resource scoping skipped", "cluster", clusterID, "error", err)
	}
	one := []ReleaseSummary{d.ReleaseSummary}
	if trackable(d.ReleaseSummary) && h.upsert(ctx, clusterID, one) && h.checker != nil {
		h.checker.TriggerOne(ReleaseKey{clusterID, d.Namespace, d.Name})
	}
	h.attachTracking(ctx, clusterID, one)
	d.Tracking = one[0].Tracking
	if d.ManagedBy == nil && h.isSelf(clusterID, d) {
		d.ManagedBy = &ManagedBy{Tool: "k8scenter"}
	}
	d.LastWrite = h.writes.get(ReleaseKey{clusterID, d.Namespace, d.Name})
	httputil.WriteData(w, d)
}

// trackable reports whether a release can be tracked: its chart was read and
// it is not an uninstalled release kept with --keep-history.
func trackable(r ReleaseSummary) bool {
	return r.Chart != "" && r.Status != string(common.StatusUninstalled)
}

// recordCtx detaches ctx from the request and bounds it, so recording what a
// read saw outlives neither the request's cancellation nor recordTimeout.
func recordCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
}

// upsert records rels as seen and reports whether any was new. A store error
// is logged, never returned.
func (h *Handler) upsert(ctx context.Context, clusterID string, rels []ReleaseSummary) bool {
	if h.store == nil {
		return false
	}
	_, inserted := upsertReleases(ctx, h.store, h.logger, clusterID, rels)
	return inserted
}

// record stores what a fresh, successful list of namespace saw (recordList).
// A release seen for the first time starts a check, so it does not wait for
// the next scheduled pass.
func (h *Handler) record(ctx context.Context, clusterID, namespace string, rels []ReleaseSummary, listedAt time.Time) {
	if h.store != nil && recordList(ctx, h.store, h.logger, clusterID, namespace, rels, listedAt) && h.checker != nil {
		h.checker.Trigger()
	}
}

// upsertReleases records rels as seen, logging rather than returning a store
// error. It reports whether the write went through and whether any release
// was new.
func upsertReleases(ctx context.Context, st trackingStore, logger *slog.Logger, clusterID string, rels []ReleaseSummary) (ok, inserted bool) {
	ctx, cancel := recordCtx(ctx)
	defer cancel()
	inserted, err := st.UpsertSnapshots(ctx, clusterID, rels)
	if err != nil {
		logger.Warn("helm snapshot record failed", "cluster", clusterID, "error", err)
		return false, false
	}
	return true, inserted
}

// recordList stores what a fresh, successful list of namespace ("" = every
// namespace), started at listedAt, saw and prunes the releases that list no
// longer holds, including uninstalled ones. A list with an unreadable release (no chart) is incomplete,
// so it prunes nothing: pruning also drops links and check state. It reports
// whether any release was recorded for the first time.
func recordList(ctx context.Context, st trackingStore, logger *slog.Logger, clusterID, namespace string, rels []ReleaseSummary, listedAt time.Time) bool {
	seen := make([]ReleaseSummary, 0, len(rels))
	complete := true
	for _, r := range rels {
		if r.Chart == "" {
			complete = false
		} else if trackable(r) {
			seen = append(seen, r)
		}
	}
	ok, inserted := upsertReleases(ctx, st, logger, clusterID, seen)
	if !ok || !complete {
		return inserted
	}
	ctx, cancel := recordCtx(ctx)
	defer cancel()
	if err := st.PruneSnapshots(ctx, clusterID, namespace, seen, listedAt); err != nil {
		logger.Warn("helm snapshot prune failed", "cluster", clusterID, "error", err)
	}
	return inserted
}

// attachTracking sets each trackable, recorded release's Tracking from one
// store read. A store error leaves tracking off rather than failing the request.
func (h *Handler) attachTracking(ctx context.Context, clusterID string, rels []ReleaseSummary) {
	if h.store == nil || len(rels) == 0 {
		return
	}
	keys := make([]ReleaseKey, len(rels))
	for i, r := range rels {
		keys[i] = ReleaseKey{clusterID, r.Namespace, r.Name}
	}
	tr, err := h.store.Tracking(ctx, clusterID, keys)
	if err != nil {
		h.logger.Warn("helm tracking read failed", "cluster", clusterID, "error", err)
		return
	}
	for i := range rels {
		// No row: never recorded (a failed write), so there is nothing to show.
		if t, ok := tr[keys[i]]; ok && trackable(rels[i]) {
			rels[i].Tracking = trackingView(rels[i].ChartVersion, t)
		}
	}
}

// trackingView builds what a client sees of t for a release deployed at
// chartVersion. A release not checked since it was seen or linked is pending.
func trackingView(chartVersion string, t Tracking) *TrackingView {
	v := &TrackingView{Status: StatusPending, LastSeen: t.LastSeen}
	if t.Link != nil {
		v.Source = &SourceView{Kind: t.Link.Kind, Ref: t.Link.Ref, Method: t.Link.Method}
	}
	if s := t.State; s != nil {
		v.Status, v.Latest, v.Candidates = s.Status, s.Latest, s.Candidates
		if s.Status != StatusPending && s.Status != StatusUnlinked { // a link change, not a check
			at := s.CheckedAt
			v.CheckedAt = &at
		}
	}
	if v.Latest != "" {
		// Latest skips a non-semver candidate, so check both sides parse.
		_, newer, ok := Latest(chartVersion, []string{v.Latest})
		_, err := semver.NewVersion(v.Latest)
		v.Comparable = ok && err == nil
		v.UpdateAvailable = v.Comparable && newer
	}
	return v
}

func (h *Handler) requireStore(w http.ResponseWriter) bool {
	if h.store == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "Helm version tracking needs the database", "")
		return false
	}
	return true
}

func (h *Handler) auditSource(r *http.Request, user *auth.User, clusterID string, action audit.Action, d *ReleaseDetail, ref string, err error) {
	result := audit.ResultSuccess
	if err != nil {
		result = audit.ResultFailure
	}
	h.auditEntry(r.Context(), r.RemoteAddr, user, clusterID, action, d, ref, result)
}

// auditEntry records action on release d. A logger error is ignored.
func (h *Handler) auditEntry(ctx context.Context, sourceIP string, user *auth.User, clusterID string, action audit.Action, d *ReleaseDetail, detail string, result audit.Result) {
	if h.audit == nil {
		return
	}
	_ = h.audit.Log(ctx, audit.Entry{
		Timestamp: time.Now(), ClusterID: clusterID, User: user.Username, SourceIP: sourceIP,
		Action: action, ResourceKind: "HelmRelease", ResourceNamespace: d.Namespace, ResourceName: d.Name,
		Result: result, Detail: detail,
	})
}

// SourceInfo is a release's link and the candidates of its last match.
type SourceInfo struct {
	Link       *Link       `json:"link"`
	Candidates []Candidate `json:"candidates"`
}

// HandleGetSource serves GET /helm/releases/{namespace}/{name}/source.
func (h *Handler) HandleGetSource(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w) {
		return
	}
	_, clusterID, d, ok := h.readReleaseAsUser(w, r)
	if !ok {
		return
	}
	k := ReleaseKey{clusterID, d.Namespace, d.Name}
	tr, err := h.store.Tracking(r.Context(), clusterID, []ReleaseKey{k})
	if err != nil {
		h.logger.Warn("helm source read failed", "cluster", clusterID, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to read the release source", "")
		return
	}
	info := SourceInfo{Link: tr[k].Link, Candidates: []Candidate{}}
	if st := tr[k].State; st != nil && st.Candidates != nil {
		info.Candidates = st.Candidates
	}
	httputil.WriteData(w, info)
}

// HandleLinkSource serves PUT /helm/releases/{namespace}/{name}/source with
// {kind, ref}: the user's manual pick of the release's upstream source.
func (h *Handler) HandleLinkSource(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w) {
		return
	}
	// Read as the user first: only a release the user can read can be linked.
	user, clusterID, d, ok := h.readReleaseAsUser(w, r)
	if !ok {
		return
	}
	var body struct {
		Kind SourceKind `json:"kind"`
		Ref  string     `json:"ref"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		httputil.WriteError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}
	if !requireTrackable(w, d) {
		return
	}
	ctx := r.Context()
	switch body.Kind {
	case SourceRepo:
		if err := ValidateRepoURL(ctx, body.Ref); errors.Is(err, ErrRepoURLNotAllowed) {
			h.logger.Info("helm repository URL refused", "cluster", clusterID, "error", err)
			httputil.WriteError(w, http.StatusBadRequest, ErrRepoURLNotAllowed.Error(), "")
			return
		} else if err != nil { // a shape error: it names only what the user typed
			httputil.WriteError(w, http.StatusBadRequest, err.Error(), "")
			return
		}
	case SourceArtifactHub:
		if !ahRefPattern.MatchString(body.Ref) {
			httputil.WriteError(w, http.StatusBadRequest, "Artifact Hub ref must be repository/package", "")
			return
		}
		if h.ah == nil {
			httputil.WriteError(w, http.StatusServiceUnavailable, "Artifact Hub is not available", "")
			return
		}
		// The package must exist; a manual pick need not carry the deployed version.
		if _, err := h.ah.Package(ctx, body.Ref); errors.Is(err, ErrUnreachable) {
			httputil.WriteError(w, http.StatusBadGateway, "Artifact Hub unreachable", "")
			return
		} else if err != nil {
			httputil.WriteError(w, http.StatusBadRequest, "Artifact Hub has no package "+body.Ref, "")
			return
		}
	case SourceRepository:
		id, err := strconv.ParseInt(body.Ref, 10, 64)
		if err == nil && h.repos != nil {
			_, _, err = h.repos.Get(ctx, id)
		} else if err == nil {
			err = ErrRepoNotFound
		}
		var numErr *strconv.NumError
		if errors.Is(err, ErrRepoNotFound) || errors.As(err, &numErr) {
			httputil.WriteError(w, http.StatusBadRequest, msgUnknownRepo, "")
			return
		} else if err != nil {
			h.logger.Warn("helm repository read failed", "error", err)
			httputil.WriteError(w, http.StatusInternalServerError, "failed to read the repository", "")
			return
		}
		body.Ref = strconv.FormatInt(id, 10) // canonical, so a repository delete drops the link
	case SourceOCI:
		if err := validateOCIRef(ctx, body.Ref); errors.Is(err, ErrRepoURLNotAllowed) {
			h.logger.Info("helm OCI reference refused", "cluster", clusterID, "error", err)
			httputil.WriteError(w, http.StatusBadRequest, msgRepoAddress, "")
			return
		} else if err != nil {
			httputil.WriteError(w, http.StatusBadRequest, err.Error(), "")
			return
		}
	default:
		httputil.WriteError(w, http.StatusBadRequest, `source kind must be "artifacthub", "repo", "repository" or "oci"`, "")
		return
	}

	k := ReleaseKey{clusterID, d.Namespace, d.Name}
	link := &Link{Kind: body.Kind, Ref: body.Ref, Chart: d.Chart, Method: LinkManual, LinkedBy: user.Username}
	if !h.replaceLink(w, r, user, d, k, link, body.Ref) {
		return
	}
	if h.checker != nil {
		h.checker.TriggerOne(k)
	}
	one := []ReleaseSummary{d.ReleaseSummary}
	h.attachTracking(ctx, clusterID, one)
	httputil.WriteData(w, one[0].Tracking)
}

// HandleUnlinkSource serves DELETE /helm/releases/{namespace}/{name}/source.
// The release is marked unlinked, which the checker does not auto-match, and
// no check is triggered: the user removed the link because it was wrong.
func (h *Handler) HandleUnlinkSource(w http.ResponseWriter, r *http.Request) {
	if !h.requireStore(w) {
		return
	}
	user, clusterID, d, ok := h.readReleaseAsUser(w, r)
	if !ok || !requireTrackable(w, d) {
		return
	}
	k := ReleaseKey{clusterID, d.Namespace, d.Name}
	ref := ""
	if tr, err := h.store.Tracking(r.Context(), clusterID, []ReleaseKey{k}); err == nil && tr[k].Link != nil {
		ref = tr[k].Link.Ref
	}
	if h.replaceLink(w, r, user, d, k, nil, ref) {
		w.WriteHeader(http.StatusNoContent)
	}
}

func requireTrackable(w http.ResponseWriter, d *ReleaseDetail) bool {
	if !trackable(d.ReleaseSummary) {
		httputil.WriteError(w, http.StatusBadRequest, "this release cannot be tracked: its chart could not be read or it is uninstalled", "")
		return false
	}
	return true
}

// replaceLink records d as seen (ReplaceLink needs its snapshot row), then
// sets or removes its link, audits the attempt and writes any error response.
func (h *Handler) replaceLink(w http.ResponseWriter, r *http.Request, user *auth.User, d *ReleaseDetail, k ReleaseKey, link *Link, ref string) bool {
	ctx := r.Context()
	action := audit.ActionHelmSourceLink
	if link == nil {
		action = audit.ActionHelmSourceUnlink
	}
	_, err := h.store.UpsertSnapshots(ctx, k.ClusterID, []ReleaseSummary{d.ReleaseSummary})
	if err == nil {
		err = h.store.ReplaceLink(ctx, k, link)
	}
	h.auditSource(r, user, k.ClusterID, action, d, ref, err)
	switch {
	case errors.Is(err, ErrNoSnapshot): // pruned between the upsert and the link
		httputil.WriteError(w, http.StatusConflict, "the release changed while its source was being saved; try again", "")
	case err != nil:
		h.logger.Warn("helm source link failed", "cluster", k.ClusterID, "action", action, "error", err)
		httputil.WriteError(w, http.StatusInternalServerError, "failed to save the release source", "")
	}
	return err == nil
}

// ahSearchResult is the part of an Artifact Hub package a client is sent.
type ahSearchResult struct {
	Ref  string `json:"ref"`
	Repo struct {
		DisplayName string `json:"displayName"`
		Verified    bool   `json:"verified"`
	} `json:"repo"`
	Version string `json:"version"`
}

// HandleSearchArtifactHub serves GET /helm/artifacthub/search?chart=.
func (h *Handler) HandleSearchArtifactHub(w http.ResponseWriter, r *http.Request) {
	if _, ok := httputil.RequireUser(w, r); !ok {
		return
	}
	chart := r.URL.Query().Get("chart")
	if chart == "" || len(chart) > 253 {
		httputil.WriteError(w, http.StatusBadRequest, "chart is required", "")
		return
	}
	if h.ah == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "Artifact Hub is not available", "")
		return
	}
	pkgs, err := h.ah.Search(r.Context(), chart)
	if errors.Is(err, ErrUnreachable) {
		httputil.WriteError(w, http.StatusBadGateway, "Artifact Hub unreachable", "")
		return
	} else if err != nil {
		h.logger.Warn("artifact hub search failed", "error", err)
		httputil.WriteError(w, http.StatusBadGateway, "Artifact Hub search failed", "")
		return
	}
	out := make([]ahSearchResult, len(pkgs))
	for i, p := range pkgs {
		out[i].Ref, out[i].Version = p.Ref, p.Version
		out[i].Repo.DisplayName, out[i].Repo.Verified = p.Repo.DisplayName, p.Repo.Verified
	}
	httputil.WriteData(w, out)
}

// HandleCheckNow serves POST /helm/check: an admin starts a version check of
// every release, at most once per checkInterval across the process. A refused
// call (no checker, not admin) does not use up the interval.
func (h *Handler) HandleCheckNow(w http.ResponseWriter, r *http.Request) {
	user, ok := httputil.RequireUser(w, r)
	if !ok {
		return
	}
	if !auth.IsAdmin(user) {
		httputil.WriteError(w, http.StatusForbidden, "admin access required", "")
		return
	}
	if h.checker == nil {
		httputil.WriteError(w, http.StatusServiceUnavailable, "version checker not running", "")
		return
	}
	h.checkMu.Lock()
	wait := checkInterval - time.Since(h.lastCheck)
	if wait > 0 {
		h.checkMu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
		httputil.WriteError(w, http.StatusTooManyRequests, "a version check was started less than a minute ago", "")
		return
	}
	h.lastCheck = time.Now()
	h.checkMu.Unlock()
	h.checker.Trigger()
	w.WriteHeader(http.StatusAccepted)
}
