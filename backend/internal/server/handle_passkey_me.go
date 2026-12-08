package server

// handle_passkey_me.go — the caller's own passkeys (passkey plan U10, U18;
// R5, R8, R34; F3; AE2). Listing and renaming need only a sign-in; adding
// and removing a passkey change how the account signs in, so they need a
// step-up window (R23).

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/notifications"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// passkeySummary is one passkey as its owner sees it. It carries no
// credential id, public key or counter; the Signal API's credential ids come
// from handleAcceptedPasskeys alone.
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

// acceptedPasskeys is the GET /auth/me/passkeys/accepted response: what the
// browser's Signal API needs to stop offering passkeys the server no longer
// has (R9). Ids are base64url, as WebAuthn's JSON forms use. UserID and
// CredentialIDs are empty for an account without passkeys, which the client
// never signals.
type acceptedPasskeys struct {
	RPID          string   `json:"rpId"`
	UserID        string   `json:"userId"`
	CredentialIDs []string `json:"credentialIds"`
}

// handleAcceptedPasskeys returns the caller's acceptedPasskeys. It is kept
// apart from the passkey list so the list stays free of credential ids.
func (s *Server) handleAcceptedPasskeys(w http.ResponseWriter, r *http.Request) {
	user, ok := passkeyOwner(w, r)
	if !ok {
		return
	}
	accepted, err := s.Passkeys.AcceptedCredentials(r.Context(), user.ID)
	if err != nil {
		s.Logger.Error("reading accepted passkeys", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read your passkeys; try again"},
		})
		return
	}
	out := acceptedPasskeys{
		RPID:          accepted.RPID,
		UserID:        base64.RawURLEncoding.EncodeToString(accepted.UserHandle),
		CredentialIDs: []string{},
	}
	for _, id := range accepted.CredentialIDs {
		out.CredentialIDs = append(out.CredentialIDs, base64.RawURLEncoding.EncodeToString(id))
	}
	writeJSON(w, http.StatusOK, api.Response{Data: out})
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
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "passkeys belong to local accounts only; this account signs in through " + user.Provider},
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

// sessionTokens continue the caller's sign-in session after a passkey
// change ended the account's sessions. They are empty when the change did
// not, or when they could not be issued (the change stands, and the caller
// signs in again). A new refresh cookie comes with them.
type sessionTokens struct {
	AccessToken string `json:"accessToken,omitempty"`
	ExpiresIn   int    `json:"expiresIn,omitempty"`
}

// continueSession re-issues the caller's tokens at epoch, after the
// caller's own passkey change moved the account's session epoch. The
// caller's old tokens carry the old epoch and stop with every other
// session's; the new ones keep the same sign-in session. The change ended
// every other session's step-up grant and kept the caller's (KTD6). The
// store refuses a change from a session the account had already moved past
// (auth.ErrSessionRevoked), so an ended session is never re-issued here.
func (s *Server) continueSession(w http.ResponseWriter, user *auth.User, epoch int64) sessionTokens {
	s.TokenValidator.InvalidateEpoch(user.ID)
	minted := *user
	minted.SessionEpoch = epoch
	token, _, err := s.issueTokenPairAt(w, &minted, true /* cookieMode */, time.Now(), user.SessionID)
	if err != nil {
		s.Logger.Error("issuing tokens after a passkey change", "error", err)
		return sessionTokens{}
	}
	return sessionTokens{AccessToken: token, ExpiresIn: int(auth.AccessTokenLifetime.Seconds())}
}

// passkeyAdded answers a finished registration. The session tokens are set
// when the passkey was the account's first, which turns the password off
// and ends its other sessions.
type passkeyAdded struct {
	Passkey passkeySummary `json:"passkey"`
	sessionTokens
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

	cred, epoch, err := s.Passkeys.FinishOwnRegistration(r.Context(), req.CeremonyID, user.ID, user.SessionID, user.SessionEpoch, req.Credential, req.Name)
	if err != nil {
		s.refusePasskeyAdd(w, r, user, err)
		return
	}

	out := passkeyAdded{Passkey: s.summarizePasskey(cred)}
	if epoch > user.SessionEpoch {
		out.sessionTokens = s.continueSession(w, user, epoch)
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
		// The sentinel's text: the store may wrap a database error in it.
		status, message = http.StatusBadRequest, auth.ErrPasskeyNameInvalid.Error()
	case errors.Is(err, passkey.ErrVerification):
		status, message, detail = http.StatusBadRequest, "the passkey could not be verified", "passkey registration failed"
		s.logPasskeyRefusal(r, "registration", user.Username, err)
	case errors.Is(err, auth.ErrDuplicatePasskey):
		status, message, detail = http.StatusConflict, "this passkey is already registered", "passkey already registered"
	case errors.Is(err, auth.ErrSessionRevoked):
		// The account's sessions were ended after this token's epoch was
		// last read; the session must not add a passkey or outlive that.
		status, message, detail = http.StatusUnauthorized, "your session has ended; sign in again", "session ended before the passkey was stored"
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

// logPasskeyRefusal records which check a passkey ceremony failed. The
// response and the audit row name no reason (passkey.ErrVerification), so
// this line is where an operator learns that an authenticator skipped user
// verification or a page was served from an unlisted origin.
func (s *Server) logPasskeyRefusal(r *http.Request, ceremony, username string, err error) {
	s.Logger.Warn("passkey verification failed", "ceremony", ceremony, "user", username,
		"reason", passkey.VerificationReason(err), "requestID", chimw.GetReqID(r.Context()))
}

// handleRenamePasskey renames one of the caller's passkeys.
func (s *Server) handleRenamePasskey(w http.ResponseWriter, r *http.Request) {
	user, ok := passkeyOwner(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "invalid request body"},
		})
		return
	}
	id := chi.URLParam(r, "id")
	if err := s.Passkeys.RenamePasskey(r.Context(), user.ID, id, req.Name); err != nil {
		status, message := http.StatusInternalServerError, "failed to rename the passkey"
		switch {
		case errors.Is(err, auth.ErrPasskeyNameInvalid):
			status, message = http.StatusBadRequest, auth.ErrPasskeyNameInvalid.Error()
		case errors.Is(err, auth.ErrPasskeyNotFound):
			status, message = http.StatusNotFound, "passkey not found"
		default:
			s.Logger.Error("renaming passkey", "error", err)
		}
		writeJSON(w, status, api.Response{Error: &api.APIError{Code: status, Message: message}})
		return
	}
	entry := s.newAuditEntry(r, user.Username, audit.ActionPasskeyRename, audit.ResultSuccess)
	entry.ResourceName = id
	entry.Detail = "passkey: " + req.Name
	s.AuditLogger.Log(r.Context(), entry)
	w.WriteHeader(http.StatusNoContent)
}

// handleRemovePasskey removes one of the caller's passkeys, never the last
// (AE2: the account would have no way to sign in). The removal ends the
// account's other sessions, the ones signed in with that passkey included;
// the caller's session continues on new tokens.
func (s *Server) handleRemovePasskey(w http.ResponseWriter, r *http.Request) {
	user, ok := passkeyOwner(w, r)
	if !ok {
		return
	}
	id := chi.URLParam(r, "id")
	removed, epoch, err := s.Passkeys.RemovePasskey(r.Context(), user.ID, id, user.SessionID, user.SessionEpoch)
	if err != nil {
		status, message := http.StatusInternalServerError, "failed to remove the passkey"
		switch {
		case errors.Is(err, auth.ErrPasskeyNotFound):
			status, message = http.StatusNotFound, "passkey not found"
		case errors.Is(err, auth.ErrLastPasskey):
			status, message = http.StatusConflict, "this is your last passkey; add another before removing it"
		case errors.Is(err, auth.ErrSessionRevoked):
			status, message = http.StatusUnauthorized, "your session has ended; sign in again"
		default:
			s.Logger.Error("removing passkey", "error", err)
		}
		writeJSON(w, status, api.Response{Error: &api.APIError{Code: status, Message: message}})
		return
	}
	tokens := s.continueSession(w, user, epoch)

	entry := s.newAuditEntry(r, user.Username, audit.ActionPasskeyRemove, audit.ResultSuccess)
	entry.ResourceName = id
	entry.Detail = "passkey: " + removed.Name
	s.AuditLogger.Log(r.Context(), entry)
	s.alertSecurity(r.Context(), user.ID, notifications.SecurityPasskeyRemoved, removed.Name)
	writeJSON(w, http.StatusOK, api.Response{Data: passkeyRemoved{
		CredentialID:  base64.RawURLEncoding.EncodeToString(removed.CredentialID),
		sessionTokens: tokens,
	}})
}

// passkeyRemoved answers a removal: the removed passkey's credential id
// (base64url), so the browser can tell its password manager to stop
// offering it (R9), and the caller's continued session.
type passkeyRemoved struct {
	CredentialID string `json:"credentialId"`
	sessionTokens
}
