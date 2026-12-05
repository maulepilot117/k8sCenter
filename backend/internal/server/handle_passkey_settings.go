package server

// handle_passkey_settings.go — the passkey hostname (passkeys always on).
//
// Passkeys are always on; what has to be known is the hostname browsers
// bind them to. The deployment can preset it (auth.passkeys.rpid), and then
// it is read-only here. Otherwise an admin saves it under Settings >
// Authentication, behind a step-up window, and until then every passkey
// ceremony answers 409 passkeys_not_configured. A change that would strand
// registered passkeys needs confirmStrand, since browsers refuse a passkey
// on any hostname but its own.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/pkg/api"
)

const (
	// reasonPasskeysNotConfigured is the 409 reason for a passkey ceremony
	// before a passkey hostname is in force.
	reasonPasskeysNotConfigured = "passkeys_not_configured"
	// reasonPasskeyHostnamePreset is the 409 reason for saving a hostname the
	// deployment presets.
	reasonPasskeyHostnamePreset = "passkey_hostname_preset"
	// reasonPasskeysWouldStrand is the 409 reason for a hostname change that
	// would stop registered passkeys working, sent without confirmStrand.
	reasonPasskeysWouldStrand = "passkeys_would_strand"
)

// requirePasskeyHostname refuses a passkey ceremony until a hostname is in
// force: 409 passkeys_not_configured before an admin saves one, 503 while it
// cannot be read. Listing, renaming and revoking passkeys do not need one.
func (s *Server) requirePasskeyHostname(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		on, err := s.passkeysOn(r.Context())
		if err != nil {
			s.writePasskeysUnreadable(w, err)
			return
		}
		if !on {
			writeJSON(w, http.StatusConflict, api.Response{Error: &api.APIError{
				Code:    http.StatusConflict,
				Message: "passkeys are not set up yet: an administrator saves the passkey hostname under Settings > Authentication",
				Reason:  reasonPasskeysNotConfigured,
			}})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// passkeyHostnameView is the passkey hostname as Settings > Authentication
// shows it.
type passkeyHostnameView struct {
	// RPID and Origins are the hostname in force; empty before one is saved.
	RPID    string   `json:"rpId"`
	Origins []string `json:"origins"`
	// Preset is a hostname the deployment sets, which cannot be changed here.
	Preset bool `json:"preset"`
	// Configured is whether a hostname is in force, so passkeys work.
	Configured bool `json:"configured"`
}

func (s *Server) passkeyHostnameView(rp passkey.Config) passkeyHostnameView {
	origins := rp.Origins
	if origins == nil {
		origins = []string{}
	}
	return passkeyHostnameView{
		RPID:       rp.RPID,
		Origins:    origins,
		Preset:     s.Passkeys != nil && s.Passkeys.Hostnames().Preset(),
		Configured: rp.RPID != "",
	}
}

// handleGetPasskeyHostname answers GET /settings/passkeys.
func (s *Server) handleGetPasskeyHostname(w http.ResponseWriter, r *http.Request) {
	rp, err := s.passkeyHostname(r.Context())
	if err != nil && !errors.Is(err, passkey.ErrNotConfigured) {
		s.writePasskeysUnreadable(w, err)
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: s.passkeyHostnameView(rp)})
}

// savePasskeyHostnameRequest is the body of PUT /settings/passkeys.
type savePasskeyHostnameRequest struct {
	RPID    string   `json:"rpId"`
	Origins []string `json:"origins"`
	// ConfirmStrand accepts that passkeys registered on other hostnames stop
	// working.
	ConfirmStrand bool `json:"confirmStrand"`
}

// handleSavePasskeyHostname answers PUT /settings/passkeys: it checks the
// hostname the way a browser will, refuses a change that would strand
// registered passkeys unless confirmed, saves it and audits the change.
func (s *Server) handleSavePasskeyHostname(w http.ResponseWriter, r *http.Request) {
	caller, _ := auth.UserFromContext(r.Context()) // RequireAdmin ran
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var req savePasskeyHostnameRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "invalid request body"},
		})
		return
	}
	if s.Passkeys == nil || s.PasskeyAccounts == nil {
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "passkey settings need the database"},
		})
		return
	}
	hosts := s.Passkeys.Hostnames()
	if hosts.Preset() {
		writeJSON(w, http.StatusConflict, api.Response{Error: &api.APIError{
			Code:    http.StatusConflict,
			Message: "the passkey hostname is set by the deployment (auth.passkeys.rpid) and cannot be changed here",
			Reason:  reasonPasskeyHostnamePreset,
		}})
		return
	}

	inv, err := s.PasskeyAccounts.PasskeyInventory(r.Context())
	if err != nil {
		s.Logger.Error("reading stored passkeys before a hostname change", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not check the registered passkeys; try again"},
		})
		return
	}
	// Passkeys bound to any other hostname stop working on this one.
	after := auth.CheckPasskeyHealth(inv, req.RPID, true)
	stranded, strandedRPIDs := after.ForeignCredentials, after.ForeignRPIDs
	if stranded > 0 && !req.ConfirmStrand {
		writeJSON(w, http.StatusConflict, api.Response{Error: &api.APIError{
			Code: http.StatusConflict,
			Message: fmt.Sprintf("%d registered passkey(s) are bound to %s and stop working on %q; confirm to save anyway",
				stranded, strings.Join(strandedRPIDs, ", "), req.RPID),
			Reason: reasonPasskeysWouldStrand,
			Extra:  map[string]any{"passkeys": stranded, "rpIds": strandedRPIDs},
		}})
		return
	}

	rp, err := hosts.Save(r.Context(), req.RPID, req.Origins)
	switch {
	case errors.Is(err, passkey.ErrInvalidHostname):
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: err.Error()},
		})
		return
	case errors.Is(err, passkey.ErrHostnamePreset):
		writeJSON(w, http.StatusConflict, api.Response{
			Error: &api.APIError{Code: http.StatusConflict, Message: err.Error(), Reason: reasonPasskeyHostnamePreset},
		})
		return
	case err != nil:
		s.Logger.Error("saving the passkey hostname", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to save the passkey hostname"},
		})
		return
	}

	entry := s.newAuditEntry(r, caller.Username, audit.ActionUpdate, audit.ResultSuccess)
	entry.ResourceKind = "Settings"
	entry.Detail = fmt.Sprintf("passkey hostname set to %q (origins %s)", rp.RPID, strings.Join(rp.Origins, ", "))
	if stranded > 0 {
		entry.Detail += fmt.Sprintf("; %d passkey(s) bound to %s stop working", stranded, strings.Join(strandedRPIDs, ", "))
	}
	s.AuditLogger.Log(r.Context(), entry)
	writeJSON(w, http.StatusOK, api.Response{Data: s.passkeyHostnameView(rp)})
}
