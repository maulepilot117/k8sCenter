package helm

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kubecenter/kubecenter/internal/httputil"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/k8s/remotecache"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// readTimeout bounds one release read, every page of the Secret list and
// every decode included.
const readTimeout = 15 * time.Second

// Handler serves Helm releases of the request's cluster, read as the
// requesting user, local and remote alike.
type Handler struct {
	clients k8s.ClusterClients
	logger  *slog.Logger
	// all caches each identity's all-namespaces list per cluster. A
	// namespaced list is read live, so the cache key stays (cluster, identity).
	all *remotecache.Cache[[]ReleaseSummary]
}

// NewHandler returns a Handler reading releases through clients.
func NewHandler(clients k8s.ClusterClients, logger *slog.Logger) *Handler {
	return &Handler{
		clients: clients,
		logger:  logger,
		all:     remotecache.New[[]ReleaseSummary](remotecache.DefaultTTL, remotecache.DefaultMaxEntries, logger),
	}
}

// EvictRemoteCache drops every identity's cached release lists for
// clusterID. Registered as a ClusterRouter evict hook.
func (h *Handler) EvictRemoteCache(clusterID string) {
	h.all.EvictCluster(clusterID)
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
		releases, err = read(ctx, ns)
	} else {
		releases, err = h.all.Get(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups, func(ctx context.Context) ([]ReleaseSummary, error) {
			return read(ctx, "")
		})
	}
	if err != nil {
		h.logger.Warn("helm release list failed", "cluster", clusterID, "error", err)
		httputil.WriteRemoteError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusOK, api.Response{Data: releases, Metadata: &api.Metadata{Total: len(releases)}})
}

// HandleGetRelease serves GET /helm/releases/{namespace}/{name}.
func (h *Handler) HandleGetRelease(w http.ResponseWriter, r *http.Request) {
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
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	d, err := GetRelease(ctx, client.CoreV1(), chi.URLParam(r, "namespace"), chi.URLParam(r, "name"))
	switch {
	case errors.Is(err, ErrReleaseNotFound):
		httputil.WriteError(w, http.StatusNotFound, "Helm release not found", "")
	case err != nil:
		h.logger.Warn("helm release read failed", "cluster", clusterID, "error", err)
		httputil.WriteRemoteError(w, err)
	default:
		// Scope objects that name no namespace from the target's own schema.
		if ts, err := h.clients.TargetSchemaFor(ctx, clusterID, user.KubernetesUsername, user.KubernetesGroups); err == nil {
			scopeRefs(ts.Mapper, d.Namespace, d.Resources)
		} else {
			h.logger.Debug("helm resource scoping skipped", "cluster", clusterID, "error", err)
		}
		httputil.WriteData(w, d)
	}
}
