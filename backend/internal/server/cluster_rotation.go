package server

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	"github.com/kubecenter/kubecenter/pkg/api"
)

func clusterRequestError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, api.Response{Error: &api.APIError{Code: code, Message: message}})
}

// Keep raw decoder, API server and database errors out of responses and logs.
// Both request types may include sensitive operator-supplied material.
func decodeClusterRequest(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		clusterRequestError(w, 400, "invalid request body")
		return false
	}
	return true
}

func (s *Server) clusterAdmin(w http.ResponseWriter, r *http.Request) *auth.User {
	u, ok := auth.UserFromContext(r.Context())
	if !ok || !auth.IsAdmin(u) || u.ID == "" {
		clusterRequestError(w, 403, "administrator required")
		return nil
	}
	if s.ClusterStore == nil || s.ClusterRouter == nil {
		clusterRequestError(w, 503, "cluster management unavailable")
		return nil
	}
	return u
}

func (s *Server) auditTarget(r *http.Request, u *auth.User, id string, action audit.Action, success bool) {
	result := audit.ResultFailure
	if success {
		result = audit.ResultSuccess
	}
	entry := s.newAuditEntry(r, u.Username, action, result)
	entry.ResourceKind = "cluster"
	entry.ResourceName = id
	s.AuditLogger.Log(r.Context(), entry)
}

type reserveTargetInput struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	URL         string `json:"apiServerUrl"`
	CA          string `json:"caCert"`
}

func (b reserveTargetInput) valid() bool {
	u, err := url.Parse(b.URL)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Hostname() != "" && u.Port() != "" && (u.EscapedPath() == "" || u.EscapedPath() == "/") && !u.ForceQuery && u.RawQuery == "" && u.Fragment == "" && validClusterName.MatchString(b.Name) && len(b.DisplayName) <= 128 && x509.NewCertPool().AppendCertsFromPEM([]byte(b.CA))
}

func (s *Server) handleCreatePendingTarget(w http.ResponseWriter, r *http.Request) {
	u := s.clusterAdmin(w, r)
	if u == nil {
		return
	}
	var input reserveTargetInput
	if !decodeClusterRequest(w, r, &input) {
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 128 || !input.valid() {
		clusterRequestError(w, 400, "provide a valid Idempotency-Key, cluster name, HTTPS origin with port and CA certificate")
		return
	}
	// The certificate pin and agent configuration both use an HTTPS
	// origin without a path. Normalize before digesting and persisting.
	origin, _ := url.Parse(input.URL) // validated by input.valid above
	input.URL = "https://" + origin.Host
	if _, err := s.ClusterRouter.RegistrationConfig(r.Context(), input.URL, "", []byte(input.CA), false); err != nil {
		clusterRequestError(w, 400, "API endpoint or CA refused by policy")
		return
	}
	id, err := generateClusterID()
	if err != nil {
		clusterRequestError(w, 500, "cannot reserve cluster")
		return
	}
	data, _ := json.Marshal(input)
	digest := sha256.Sum256(data)
	target, err := s.ClusterStore.ReserveTarget(r.Context(), store.PendingTarget{ID: id, Name: input.Name, DisplayName: input.DisplayName, APIServerURL: input.URL, CAData: []byte(input.CA)}, u.ID, key, digest[:])
	if err != nil {
		s.auditTarget(r, u, id, audit.ActionCreate, false)
		if errors.Is(err, store.ErrClusterNameTaken) || errors.Is(err, store.ErrClusterConflict) {
			clusterRequestError(w, 409, "cluster name or idempotency key already in use")
		} else {
			clusterRequestError(w, 500, "cannot reserve cluster")
		}
		return
	}
	s.auditTarget(r, u, target.ID, audit.ActionCreate, true)
	writeJSON(w, http.StatusCreated, api.Response{Data: target})
}

func (s *Server) handleCancelPendingTarget(w http.ResponseWriter, r *http.Request) {
	u := s.clusterAdmin(w, r)
	if u == nil {
		return
	}
	id := chi.URLParam(r, "clusterID")
	err := s.ClusterStore.CancelTarget(r.Context(), id)
	s.auditTarget(r, u, id, audit.ActionDelete, err == nil)
	if errors.Is(err, store.ErrClusterConflict) {
		clusterRequestError(w, 409, "target is not pending")
		return
	}
	if err != nil {
		clusterRequestError(w, 500, "cannot cancel pending target")
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: map[string]string{"status": "cancelled"}})
}

type rotateClusterInput struct {
	Token              string    `json:"token"`
	CredentialRevision int64     `json:"credentialRevision"`
	Generation         time.Time `json:"generation"`
}

func (s *Server) handleRotateClusterCredential(w http.ResponseWriter, r *http.Request) {
	u := s.clusterAdmin(w, r)
	if u == nil {
		return
	}
	id := chi.URLParam(r, "clusterID")
	var input rotateClusterInput
	if !decodeClusterRequest(w, r, &input) {
		return
	}
	if input.Token == "" || len(input.Token) > 65536 || strings.ContainsAny(input.Token, " \t\r\n") || input.CredentialRevision < 1 || input.Generation.IsZero() {
		clusterRequestError(w, 400, "token, credentialRevision and generation are required")
		return
	}
	done := false
	defer func() { s.auditTarget(r, u, id, audit.ActionUpdate, done) }()
	current, err := s.ClusterStore.Get(r.Context(), id)
	if err != nil || current.IsLocal {
		clusterRequestError(w, 404, "remote cluster not found")
		return
	}
	if current.CredentialRevision != input.CredentialRevision || !current.CreatedAt.Equal(input.Generation) {
		clusterRequestError(w, 409, "cluster changed, reload before retrying")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	pin, err := s.ClusterRouter.VerifyReplacement(ctx, current, input.Token)
	if err != nil {
		clusterRequestError(w, 422, "unable to verify pinned CA, kube-system UID and matching request identity")
		return
	}
	err = s.ClusterStore.RotateCredential(ctx, current, input.Token, pin)
	if errors.Is(err, store.ErrClusterConflict) {
		clusterRequestError(w, 409, "cluster changed, reload before retrying")
		return
	}
	if err != nil {
		// Ambiguous commit. Drop cached credentials and resolve from the database.
		s.ClusterRouter.EvictCluster(id)
		clusterRequestError(w, 503, "credential outcome unavailable, reload before retrying")
		return
	}
	s.ClusterRouter.EvictCluster(id)
	done = true
	writeJSON(w, 200, api.Response{Data: map[string]any{"id": id, "generation": current.CreatedAt, "credentialRevision": current.CredentialRevision + 1}})
}

func (s *Server) handleClusterReadiness(w http.ResponseWriter, r *http.Request) {
	u := s.clusterAdmin(w, r)
	if u == nil {
		return
	}
	id := chi.URLParam(r, "clusterID")
	c, err := s.ClusterStore.Get(r.Context(), id)
	if err != nil || c.IsLocal {
		clusterRequestError(w, 404, "remote cluster not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	state := "unknown"
	var denied *k8s.ImpersonationDeniedError
	err = s.ClusterRouter.CanImpersonate(ctx, id, u.KubernetesUsername, u.KubernetesGroups)
	if err == nil {
		state = "allowed"
	} else if errors.As(err, &denied) {
		state = "denied"
	}
	latest, err := s.ClusterStore.Get(r.Context(), id)
	if err != nil || !latest.CreatedAt.Equal(c.CreatedAt) || latest.CredentialRevision != c.CredentialRevision {
		clusterRequestError(w, 409, "cluster changed, reload before retrying")
		return
	}
	data := map[string]any{"id": id, "generation": latest.CreatedAt, "credentialRevision": latest.CredentialRevision,
		"connectivity": latest.Status, "lastProbedAt": latest.LastProbedAt, "callerImpersonation": state}
	if denied != nil {
		data["deniedResource"] = denied.Resource
		data["deniedName"] = denied.Name
	}
	writeJSON(w, 200, api.Response{Data: data})
}
