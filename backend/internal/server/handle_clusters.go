package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	"github.com/kubecenter/kubecenter/pkg/api"
	"k8s.io/client-go/kubernetes"
)

var validClusterName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// handleListClusters returns all registered clusters.
func (s *Server) handleListClusters(w http.ResponseWriter, r *http.Request) {
	if s.ClusterStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: 503, Message: "cluster management requires a database"},
		})
		return
	}

	clusters, err := s.ClusterStore.List(r.Context())
	if err != nil {
		s.Logger.Error("failed to list clusters", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to list clusters"},
		})
		return
	}

	writeJSON(w, http.StatusOK, api.Response{Data: clusters})
}

// handleGetCluster returns a single cluster by ID (credentials excluded).
func (s *Server) handleGetCluster(w http.ResponseWriter, r *http.Request) {
	if s.ClusterStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: 503, Message: "cluster management requires a database"},
		})
		return
	}

	id := chi.URLParam(r, "clusterID")
	cluster, err := s.ClusterStore.Get(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, api.Response{
			Error: &api.APIError{Code: 404, Message: "cluster not found"},
		})
		return
	}

	// Strip credentials from response
	cluster.CAData = nil
	cluster.AuthData = nil

	writeJSON(w, http.StatusOK, api.Response{Data: cluster})
}

// handleCreateCluster registers a new cluster.
func (s *Server) handleCreateCluster(w http.ResponseWriter, r *http.Request) {
	if s.ClusterStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: 503, Message: "cluster management requires a database"},
		})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MB max

	var req struct {
		Name         string `json:"name"`
		DisplayName  string `json:"displayName"`
		APIServerURL string `json:"apiServerUrl"`
		CACert       string `json:"caCert"`
		Token        string `json:"token"`
		// AllowInsecureTLS opts the cluster into the legacy "no CA → skip TLS
		// verification" behaviour for self-signed homelab control planes. Admin-
		// only; the connection test below will reject the registration when set
		// without an admin role in context. F#5 security audit 2026-05-22.
		AllowInsecureTLS bool `json:"allowInsecureTLS"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid request body"},
		})
		return
	}

	// F#5 — only admins may register a cluster with TLS verification disabled.
	// Non-admin contexts get the silent-MITM defense regardless of what they
	// requested.
	if req.AllowInsecureTLS {
		user, _ := auth.UserFromContext(r.Context())
		if user == nil || !auth.IsAdmin(user) {
			writeJSON(w, http.StatusForbidden, api.Response{
				Error: &api.APIError{Code: 403, Message: "allowInsecureTLS requires admin role"},
			})
			return
		}
	}

	// Validate required fields
	if req.Name == "" || req.APIServerURL == "" || req.Token == "" {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "name, apiServerUrl, and token are required"},
		})
		return
	}

	// Validate display name length
	if len(req.DisplayName) > 128 {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "displayName too long (max 128 chars)"},
		})
		return
	}

	// Validate cluster name format (DNS label)
	if !validClusterName.MatchString(req.Name) {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "name must be lowercase alphanumeric with hyphens (max 63 chars)"},
		})
		return
	}

	// Validate API server URL — must be HTTPS
	parsedURL, err := url.Parse(req.APIServerURL)
	if err != nil || !strings.EqualFold(parsedURL.Scheme, "https") || parsedURL.Host == "" {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "apiServerUrl must be a valid HTTPS URL"},
		})
		return
	}

	// Validate token length
	if len(req.Token) > 65536 {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "token too large (max 64KB)"},
		})
		return
	}

	// F#5 — reject registrations that would be unusable. Either pin trust to a
	// CA or explicitly opt into the silent-MITM behaviour. Without one of these
	// the cluster_router will refuse to build a remote config later anyway, so
	// surface the failure at registration time rather than after persistence.
	if len(req.CACert) == 0 && !req.AllowInsecureTLS {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{
				Code:    400,
				Message: "caCert is required unless allowInsecureTLS is true",
				Detail:  "Provide the cluster's CA certificate, or set allowInsecureTLS=true to opt into unverified TLS (homelab self-signed control planes only).",
			},
		})
		return
	}

	// Preflight and dial use the same operator-owned endpoint policy.
	testCfg, err := s.ClusterRouter.RegistrationConfig(r.Context(), req.APIServerURL, req.Token, []byte(req.CACert), req.AllowInsecureTLS)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{Error: &api.APIError{Code: 400, Message: "API server URL or CA refused by endpoint policy"}})
		return
	}
	testCfg.Timeout = 10 * time.Second
	if err := k8s.ApplyClusterTLS(testCfg, req.Name, []byte(req.CACert), req.AllowInsecureTLS, s.Logger); err != nil {
		// Should be unreachable given the pre-conditions above; surface
		// it as a 400 anyway so any future relaxation of those pre-
		// conditions can't bypass the policy silently.
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "TLS policy rejected the cluster configuration", Detail: err.Error()},
		})
		return
	}
	testClient, err := kubernetes.NewForConfig(testCfg)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "invalid cluster configuration"},
		})
		return
	}
	testVersion, err := testClient.Discovery().ServerVersion()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "connection test failed — verify URL, token, and CA certificate"},
		})
		return
	}

	// Connectivity and permission to impersonate a particular user are
	// distinct. A role scoped to named users cannot pass an unnamed review.
	var pin store.CredentialPin
	if !req.AllowInsecureTLS {
		pin, err = k8s.RegistrationPin(r.Context(), testClient)
		if err != nil {
			clusterRequestError(w, 400, "cluster request identity or kube-system namespace UID could not be verified")
			return
		}
	} else if _, err := k8s.RequestIdentity(r.Context(), testClient); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{Error: &api.APIError{Code: 400, Message: "cluster request identity could not be verified"}})
		return
	}

	id, err := generateClusterID()
	if err != nil {
		s.Logger.Error("failed to generate cluster ID", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "internal error"},
		})
		return
	}

	record := store.ClusterRecord{
		ID:                 id,
		Name:               req.Name,
		DisplayName:        req.DisplayName,
		APIServerURL:       req.APIServerURL,
		CAData:             []byte(req.CACert),
		AuthType:           "token",
		AuthData:           []byte(req.Token),
		AllowInsecureTLS:   req.AllowInsecureTLS,
		CredentialRevision: 1,
		CredentialPin:      pin,
	}

	if err := s.ClusterStore.Create(r.Context(), record); err != nil {
		if errors.Is(err, store.ErrClusterNameTaken) {
			writeJSON(w, http.StatusConflict, api.Response{
				Error: &api.APIError{Code: 409, Message: "a cluster named " + req.Name + " is already registered"},
			})
			return
		}
		s.Logger.Error("failed to create cluster", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to register cluster"},
		})
		return
	}

	// Never overwrite the status of a concurrent replacement or newer probe.
	if created, err := s.ClusterStore.Get(r.Context(), id); err == nil {
		record = *created
		if record.CredentialRevision == 1 && record.LastProbedAt == nil {
			if err := s.ClusterStore.UpdateProbeStatus(r.Context(), created, k8s.StatusConnected.String(), "", testVersion.GitVersion, 0); err == nil {
				record.Status = k8s.StatusConnected.String()
				record.K8sVersion = testVersion.GitVersion
			}
		}
	}

	// Audit log
	user, _ := auth.UserFromContext(r.Context())
	if user != nil {
		entry := s.newAuditEntry(r, user.Username, audit.ActionCreate, audit.ResultSuccess)
		entry.ResourceKind = "cluster"
		entry.ResourceName = req.Name
		entry.Detail = "cluster registered: " + req.Name
		s.AuditLogger.Log(r.Context(), entry)
	}

	// Return the cluster (without credentials)
	record.CAData = nil
	record.AuthData = nil
	writeJSON(w, http.StatusCreated, api.Response{Data: record})
}

// handleDeleteCluster removes a registered cluster.
func (s *Server) handleDeleteCluster(w http.ResponseWriter, r *http.Request) {
	deleteRecord := s.deleteClusterRecord
	if deleteRecord == nil {
		if s.ClusterStore == nil {
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: 503, Message: "cluster management requires a database"},
			})
			return
		}
		deleteRecord = s.ClusterStore.Delete
	}

	id := chi.URLParam(r, "clusterID")
	if err := deleteRecord(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrClusterNotFound) {
			writeJSON(w, http.StatusNotFound, api.Response{
				Error: &api.APIError{Code: 404, Message: "cluster not found or cannot be deleted"},
			})
			return
		}
		// Don't leak internal database errors
		s.Logger.Error("failed to delete cluster", "clusterID", id, "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: 500, Message: "failed to delete cluster"},
		})
		return
	}

	// Evict cached remote clients for the deleted cluster
	if s.ClusterRouter != nil {
		s.ClusterRouter.EvictCluster(id)
	}
	// The binding row goes with the cluster (FK cascade); drop its cached
	// Prometheus client too.
	s.evictMetricsClient(id)
	// Its Helm releases are no longer checked or alerted on.
	if s.forgetHelmCluster != nil {
		s.forgetHelmCluster(r.Context(), id)
	} else if s.HelmHandler != nil {
		s.HelmHandler.ForgetCluster(r.Context(), id)
	}

	// Audit log
	user, _ := auth.UserFromContext(r.Context())
	if user != nil {
		entry := s.newAuditEntry(r, user.Username, audit.ActionDelete, audit.ResultSuccess)
		entry.ResourceKind = "cluster"
		entry.ResourceName = id
		s.AuditLogger.Log(r.Context(), entry)
	}

	writeJSON(w, http.StatusOK, api.Response{Data: map[string]string{"status": "deleted"}})
}

// handleTestCluster triggers an on-demand health probe for a registered cluster.
func (s *Server) handleTestCluster(w http.ResponseWriter, r *http.Request) {
	if s.ClusterStore == nil || s.ClusterProber == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: 503, Message: "cluster management requires a database"},
		})
		return
	}

	id := chi.URLParam(r, "clusterID")

	record, err := s.ClusterProber.ProbeOne(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: 400, Message: "probe failed"},
		})
		return
	}

	// Audit log
	user, _ := auth.UserFromContext(r.Context())
	if user != nil {
		entry := s.newAuditEntry(r, user.Username, "test", audit.ResultSuccess)
		entry.ResourceKind = "cluster"
		entry.ResourceName = id
		s.AuditLogger.Log(r.Context(), entry)
	}

	// Return fresh record directly (credentials stripped by json:"-" tags)
	record.CAData = nil
	record.AuthData = nil
	writeJSON(w, http.StatusOK, api.Response{Data: record})
}

// generateClusterID creates a 128-bit cryptographically random ID.
func generateClusterID() (string, error) {
	b := make([]byte, 16) // 128 bits
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
