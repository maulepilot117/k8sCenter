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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/config"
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
	// reasonPasskeyOriginUnlisted is the 409 reason for a hostname whose
	// origins leave out the address the admin is saving it from, sent
	// without confirmOrigin: passkeys would not work there.
	reasonPasskeyOriginUnlisted = "passkey_origin_unlisted"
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
			writePasskeysNotConfigured(w, "passkeys are not set up yet: an administrator saves the passkey hostname under Settings > Authentication")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writePasskeysNotConfigured answers 409 passkeys_not_configured: no
// hostname is in force yet. Every route that needs one answers this, and
// writePasskeysUnreadable (503) when it cannot be read, so a client tells
// "set it up" from "try again" by the reason alone.
func writePasskeysNotConfigured(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusConflict, api.Response{Error: &api.APIError{
		Code:    http.StatusConflict,
		Message: message,
		Reason:  reasonPasskeysNotConfigured,
	}})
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
	// Invalid is why the saved hostname fails validation (it was edited
	// outside k8sCenter); RPID and Origins then show what is stored, and
	// saving a corrected one replaces it. Empty when it is valid.
	Invalid string `json:"invalid,omitempty"`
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

// handleGetPasskeyHostname answers GET /settings/passkeys. A saved hostname
// that fails validation is shown with the reason, so an admin can correct
// it here rather than in the database; it is never in force.
func (s *Server) handleGetPasskeyHostname(w http.ResponseWriter, r *http.Request) {
	rp, err := s.passkeyHostname(r.Context())
	switch {
	case errors.Is(err, passkey.ErrSavedHostnameInvalid):
		saved, readErr := s.Passkeys.Hostnames().Saved(r.Context())
		if readErr != nil {
			s.writePasskeysUnreadable(w, readErr)
			return
		}
		view := s.passkeyHostnameView(passkey.Config{RPID: saved.RPID, Origins: saved.Origins})
		view.Configured = false
		view.Invalid = err.Error()
		writeJSON(w, http.StatusOK, api.Response{Data: view})
		return
	case err != nil && !errors.Is(err, passkey.ErrNotConfigured):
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
	// PageOrigin is the address the admin is saving from. When Origins
	// leaves it out, passkeys will not work there, which needs
	// ConfirmOrigin. Empty skips the check (scripts).
	PageOrigin    string `json:"pageOrigin"`
	ConfirmOrigin bool   `json:"confirmOrigin"`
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

	// Check the hostname the way a browser will before anything else, so a
	// typo answers 400 rather than a confirmation it could never pass.
	if err := config.ValidatePasskeyHostname(req.RPID, req.Origins); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: fmt.Errorf("%w: %w", passkey.ErrInvalidHostname, err).Error()},
		})
		return
	}

	if req.PageOrigin != "" && !slices.Contains(req.Origins, req.PageOrigin) && !req.ConfirmOrigin {
		writeJSON(w, http.StatusConflict, api.Response{Error: &api.APIError{
			Code: http.StatusConflict,
			Message: fmt.Sprintf("you are saving this from %s, which is not one of the addresses listed, so passkeys will not work there; confirm to save anyway",
				req.PageOrigin),
			Reason: reasonPasskeyOriginUnlisted,
			Extra:  map[string]any{"origin": req.PageOrigin},
		}})
		return
	}

	stranded, strandedRPIDs, err := s.passkeysStrandedBy(r.Context(), req.RPID)
	if err != nil {
		s.Logger.Error("reading stored passkeys before a hostname change", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not check the registered passkeys; try again"},
		})
		return
	}
	if stranded > 0 && !req.ConfirmStrand {
		// A caller whose own passkeys all stop working keeps the current
		// identity confirmation only until it expires: say so, since the
		// way back after that is the recover-admin command.
		includesYou, err := s.callerPasskeysStranded(r.Context(), caller.ID, req.RPID, strandedRPIDs)
		if err != nil {
			s.Logger.Error("reading the caller's passkeys before a hostname change", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not check the registered passkeys; try again"},
			})
			return
		}
		msg := fmt.Sprintf("%d registered passkey(s) are bound to %s and stop working on %q", stranded, strings.Join(strandedRPIDs, ", "), req.RPID)
		if includesYou {
			msg += fmt.Sprintf("; yours are among them, so register a passkey at https://%s before your identity confirmation expires, or only the recover-admin command will let you back in", req.RPID)
		}
		writeJSON(w, http.StatusConflict, api.Response{Error: &api.APIError{
			Code:    http.StatusConflict,
			Message: msg + "; confirm to save anyway",
			Reason:  reasonPasskeysWouldStrand,
			Extra:   map[string]any{"passkeys": stranded, "rpIds": strandedRPIDs, "includesYou": includesYou},
		}})
		return
	}

	rp, err := hosts.Save(r.Context(), req.RPID, req.Origins)
	if err != nil {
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

// passkeysStrandedBy counts the registered passkeys that stop working when
// rpID replaces the hostname in force, and the hostnames they are bound to.
// With a hostname in force only the passkeys bound to it are newly lost:
// those bound elsewhere stopped working at an earlier change. Before any
// hostname is in force every passkey not bound to rpID is counted.
func (s *Server) passkeysStrandedBy(ctx context.Context, rpID string) (int, []string, error) {
	// An invalid saved hostname is in force nowhere, so every passkey not
	// bound to rpID counts, as before any hostname.
	current, err := s.passkeyHostname(ctx)
	if err != nil && !errors.Is(err, passkey.ErrNotConfigured) && !errors.Is(err, passkey.ErrSavedHostnameInvalid) {
		return 0, nil, err
	}
	inv, err := s.PasskeyAccounts.PasskeyInventory(ctx)
	if err != nil {
		return 0, nil, err
	}
	if current.RPID == "" {
		h := auth.CheckPasskeyHealth(inv, rpID, true)
		return h.ForeignCredentials, h.ForeignRPIDs, nil
	}
	if n := inv.CredentialsByRPID[current.RPID]; current.RPID != rpID && n > 0 {
		return n, []string{current.RPID}, nil
	}
	return 0, nil, nil
}

// callerPasskeysStranded reports whether userID holds passkeys bound to a
// hostname in stranded and none bound to rpID, so the change leaves them
// no passkey that works.
func (s *Server) callerPasskeysStranded(ctx context.Context, userID, rpID string, stranded []string) (bool, error) {
	creds, err := s.Passkeys.Passkeys(ctx, userID)
	if err != nil {
		return false, err
	}
	losing := false
	for _, c := range creds {
		if c.RPID == rpID {
			return false, nil
		}
		losing = losing || slices.Contains(stranded, c.RPID)
	}
	return losing, nil
}
