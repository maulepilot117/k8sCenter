package server

// handle_passkey_me.go — the caller's own passkeys (passkey plan U10, U18;
// R5, R8, R34; F3). Listing needs only a sign-in; adding a passkey needs a
// step-up window (R23). Rename and removal follow in U18-B.

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/notifications"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// passkeySummary is one passkey as its owner sees it. The credential id,
// public key and counters never leave the server.
type passkeySummary struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Provider names the password manager or security key, from the
	// passkey's AAGUID; "Unknown provider" when it reports none.
	Provider string `json:"provider"`
	// Synced reports a passkey that can be synced across devices (backup
	// eligible). False means it is bound to one device. It is what the
	// authenticator reports, not an attested fact (R34).
	Synced    bool      `json:"synced"`
	CreatedAt time.Time `json:"createdAt"`
	// LastUsedAt is null for a passkey never used to sign in or step up.
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

func (s *Server) summarizePasskey(c auth.PasskeyCredential) passkeySummary {
	return passkeySummary{
		ID:         c.ID,
		Name:       c.Name,
		Provider:   s.ProviderNames.Name(c.AAGUID),
		Synced:     c.BackupEligible,
		CreatedAt:  c.CreatedAt,
		LastUsedAt: c.LastUsedAt,
	}
}

// handleListMyPasskeys lists the caller's passkeys, oldest first. An account
// that is not local, or an install without passkeys, has none.
func (s *Server) handleListMyPasskeys(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	out := []passkeySummary{}
	if user.Provider == "local" && s.Passkeys != nil {
		creds, err := s.Passkeys.Passkeys(r.Context(), user.ID)
		if err != nil {
			s.Logger.Error("listing passkeys", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, api.Response{
				Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read your passkeys; try again"},
			})
			return
		}
		for _, c := range creds {
			out = append(out, s.summarizePasskey(c))
		}
	}
	writeJSON(w, http.StatusOK, api.Response{Data: out, Metadata: &api.Metadata{Total: len(out)}})
}

// passkeyOwner returns the signed-in caller when their account can hold
// passkeys, or writes the refusal and reports false. Only local accounts can:
// an LDAP or OIDC account signs in through its directory or identity
// provider.
func passkeyOwner(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
		return nil, false
	}
	if user.Provider != "local" {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "passkeys can be added to local accounts only; this account signs in through " + user.Provider},
		})
		return nil, false
	}
	w.Header().Set("Cache-Control", "no-store")
	return user, true
}

// handleAddPasskeyBegin starts registering a passkey on the caller's own
// account.
func (s *Server) handleAddPasskeyBegin(w http.ResponseWriter, r *http.Request) {
	user, ok := passkeyOwner(w, r)
	if !ok {
		return
	}
	creation, ceremonyID, err := s.Passkeys.BeginRegistration(r.Context(), user.ID, nil)
	if err != nil {
		s.Logger.Error("beginning passkey registration", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to begin adding a passkey"},
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: passkeyCeremony{CeremonyID: ceremonyID, Options: creation}})
}

// passkeyAdded answers a finished registration.
type passkeyAdded struct {
	Passkey passkeySummary `json:"passkey"`
	// AccessToken and ExpiresIn are set when adding the passkey ended the
	// account's other sessions (its first passkey turns the password off):
	// the caller's old token stops, and this one continues its session. A
	// new refresh cookie comes with them.
	AccessToken string `json:"accessToken,omitempty"`
	ExpiresIn   int    `json:"expiresIn,omitempty"`
}

// handleAddPasskeyFinish verifies the browser's new passkey and stores it on
// the caller's account. The ceremony must have been begun by the same
// account. The first passkey turns the account's password off and ends its
// other sessions (KTD4, KTD6); the caller's session continues on new tokens.
func (s *Server) handleAddPasskeyFinish(w http.ResponseWriter, r *http.Request) {
	user, ok := passkeyOwner(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var req struct {
		passkeyFinish
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validCeremonyID(req.CeremonyID) || len(req.Credential) == 0 {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "invalid request body"},
		})
		return
	}

	before, err := s.Passkeys.Passkeys(r.Context(), user.ID)
	if err != nil {
		s.Logger.Error("listing passkeys before adding one", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read your passkeys; try again"},
		})
		return
	}
	first := len(before) == 0

	cred, epoch, err := s.Passkeys.FinishOwnRegistration(r.Context(), req.CeremonyID, user.ID, req.Credential, req.Name)
	if err != nil {
		s.refusePasskeyAdd(w, r, user, err)
		return
	}

	out := passkeyAdded{Passkey: s.summarizePasskey(cred)}
	if epoch > user.SessionEpoch {
		// The caller's token carries the old epoch and now stops; continue
		// the same sign-in session, step-up window included, at the new one.
		// Its refresh token is refused for the same reason.
		s.TokenValidator.InvalidateEpoch(user.ID)
		minted := *user
		minted.SessionEpoch = epoch
		token, _, err := s.issueTokenPairAt(w, &minted, true /* cookieMode */, time.Now(), user.SessionID)
		if err != nil {
			// The passkey is stored; the caller signs in again with it.
			s.Logger.Error("issuing tokens after adding a passkey", "error", err)
		} else {
			out.AccessToken, out.ExpiresIn = token, int(auth.AccessTokenLifetime.Seconds())
		}
	}

	entry := s.newAuditEntry(r, user.Username, audit.ActionPasskeyAdd, audit.ResultSuccess)
	entry.ResourceName = cred.ID
	entry.Detail = "passkey: " + cred.Name
	if first {
		entry.Detail += "; password sign-in turned off"
	}
	s.AuditLogger.Log(r.Context(), entry)
	s.alertSecurity(r.Context(), user.ID, notifications.SecurityPasskeyAdded, cred.Name)
	if first {
		s.alertSecurity(r.Context(), user.ID, notifications.SecurityPasswordRemoved, "")
	}
	writeJSON(w, http.StatusCreated, api.Response{Data: out})
}

// refusePasskeyAdd answers a registration that stored no passkey, auditing
// the ones the browser's response caused.
func (s *Server) refusePasskeyAdd(w http.ResponseWriter, r *http.Request, user *auth.User, err error) {
	status, message, detail := http.StatusInternalServerError, "failed to add the passkey", ""
	switch {
	case errors.Is(err, auth.ErrPasskeyNameInvalid):
		status, message = http.StatusBadRequest, err.Error()
	case errors.Is(err, passkey.ErrVerification):
		status, message, detail = http.StatusBadRequest, "the passkey could not be verified", "passkey registration failed"
	case errors.Is(err, auth.ErrDuplicatePasskey):
		status, message, detail = http.StatusConflict, "this passkey is already registered", "passkey already registered"
	default:
		s.Logger.Error("finishing passkey registration", "error", err)
	}
	if detail != "" {
		entry := s.newAuditEntry(r, user.Username, audit.ActionPasskeyAdd, audit.ResultFailure)
		entry.Detail = detail
		s.AuditLogger.Log(r.Context(), entry)
	}
	writeJSON(w, status, api.Response{Error: &api.APIError{Code: status, Message: message}})
}
