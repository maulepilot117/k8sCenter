package server

// handle_client_ip_proxies.go — the proxies the frontend accepts a
// forwarded client IP from.
//
// The frontend reads the browser's address from X-Forwarded-For. It may
// believe that header only when a real proxy (ingress, load balancer) wrote
// it, and only the install knows which addresses those are. An admin lists
// them under Settings, or server.clientIPProxyCIDRs presets them (then read
// only). The frontend fetches the list from GET /internal/client-ip-proxies,
// which answers only the frontend's own pods; it holds no credentials, so
// the backend recognises it by address. Without a list the frontend keeps
// its default: a hop from a private address is trusted.

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/server/middleware"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// reasonClientIPProxiesPreset is the 409 reason for saving a list the
// deployment presets.
const reasonClientIPProxiesPreset = "client_ip_proxies_preset"

// clientIPProxyStore keeps the admin-saved list (store.SettingsService).
type clientIPProxyStore interface {
	ClientIPProxies(ctx context.Context) ([]string, error)
	SetClientIPProxies(ctx context.Context, cidrs []string) error
}

// clientIPProxiesView is the list as Settings shows it.
type clientIPProxiesView struct {
	CIDRs []string `json:"cidrs"`
	// Preset is a list the deployment sets, which cannot be changed here.
	Preset bool `json:"preset"`
}

// clientIPProxies returns the list in force: the preset when the deployment
// sets one, else the saved list.
func (s *Server) clientIPProxies(ctx context.Context) (clientIPProxiesView, error) {
	if preset := s.Config.Server.ClientIPProxyCIDRs; len(preset) > 0 {
		return clientIPProxiesView{CIDRs: preset, Preset: true}, nil
	}
	if s.ClientIPProxyStore == nil {
		return clientIPProxiesView{CIDRs: []string{}}, nil
	}
	cidrs, err := s.ClientIPProxyStore.ClientIPProxies(ctx)
	if cidrs == nil {
		cidrs = []string{}
	}
	return clientIPProxiesView{CIDRs: cidrs}, err
}

// handleGetClientIPProxies answers GET /settings/client-ip-proxies.
func (s *Server) handleGetClientIPProxies(w http.ResponseWriter, r *http.Request) {
	view, err := s.clientIPProxies(r.Context())
	if err != nil {
		s.Logger.Error("reading the client IP proxies", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read the proxy list; try again"},
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: view})
}

// handleSaveClientIPProxies answers PUT /settings/client-ip-proxies.
func (s *Server) handleSaveClientIPProxies(w http.ResponseWriter, r *http.Request) {
	caller, _ := auth.UserFromContext(r.Context()) // RequireAdmin ran
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var req struct {
		CIDRs []string `json:"cidrs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "invalid request body"},
		})
		return
	}
	if len(s.Config.Server.ClientIPProxyCIDRs) > 0 {
		writeJSON(w, http.StatusConflict, api.Response{Error: &api.APIError{
			Code:    http.StatusConflict,
			Message: "the proxy list is set by the deployment (server.clientIPProxyCIDRs) and cannot be changed here",
			Reason:  reasonClientIPProxiesPreset,
		}})
		return
	}
	if s.ClientIPProxyStore == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "the proxy list needs the database"},
		})
		return
	}
	cidrs := make([]string, 0, len(req.CIDRs))
	for _, c := range req.CIDRs {
		if c = strings.TrimSpace(c); c != "" && !slices.Contains(cidrs, c) {
			cidrs = append(cidrs, c)
		}
	}
	if err := config.ValidateClientIPProxyCIDRs(cidrs); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: err.Error()},
		})
		return
	}
	if err := s.ClientIPProxyStore.SetClientIPProxies(r.Context(), cidrs); err != nil {
		s.Logger.Error("saving the client IP proxies", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to save the proxy list"},
		})
		return
	}
	entry := s.newAuditEntry(r, caller.Username, audit.ActionUpdate, audit.ResultSuccess)
	entry.ResourceKind = "Settings"
	entry.Detail = "client IP proxies: " + strings.Join(cidrs, ", ")
	s.AuditLogger.Log(r.Context(), entry)
	writeJSON(w, http.StatusOK, api.Response{Data: clientIPProxiesView{CIDRs: cidrs}})
}

// handleInternalClientIPProxies answers GET /internal/client-ip-proxies for
// the frontend's own pods: the TCP peer must be one, and the request must
// carry no forwarded address, which only a request the frontend relays
// for a browser has. Anyone else gets 404.
func (s *Server) handleInternalClientIPProxies(w http.ResponseWriter, r *http.Request) {
	peer := middleware.SocketPeerFromContext(r.Context())
	if peer == "" {
		peer = r.RemoteAddr
	}
	host, _, err := net.SplitHostPort(peer)
	if err != nil {
		host = peer
	}
	ip := net.ParseIP(host)
	relayed := r.Header.Get("X-Real-IP") != "" || r.Header.Get("X-Forwarded-For") != ""
	if s.frontendPeer == nil || ip == nil || !s.frontendPeer(ip) || relayed {
		http.NotFound(w, r)
		return
	}
	view, err := s.clientIPProxies(r.Context())
	if err != nil {
		s.Logger.Error("reading the client IP proxies for the frontend", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read the proxy list"},
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: map[string][]string{"cidrs": view.CIDRs}})
}
