package server

// handle_passkey_login.go — passkey sign-in (passkey plan U10, F4).
//
// POST /auth/passkey/login/begin returns the options the browser passes to
// navigator.credentials.get and a ceremony id; POST /auth/passkey/login/finish
// takes the browser's response with that id and, when it verifies, signs the
// account in exactly as a password sign-in does. Both are public, sit behind
// the passkey limiter (KTD10), and are registered only while passkeys are
// configured.

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// PasskeyCeremonyRate is how many public passkey requests one IP may make a
// minute (KTD10).
const PasskeyCeremonyRate = 30

// maxCeremonyIDLen bounds the ceremony id a client sends back. Ids are
// UUIDs; anything longer is not one and is refused before the store is read.
const maxCeremonyIDLen = 64

// validCeremonyID accepts the letters, digits and hyphens a ceremony id is
// made of. Anything else (a NUL byte, invalid UTF-8) is refused as a bad
// request, so it never reaches PostgreSQL as a server error.
func validCeremonyID(id string) bool {
	if id == "" || len(id) > maxCeremonyIDLen {
		return false
	}
	for _, c := range []byte(id) {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// passkeySignInFailed is the one body every failed sign-in gets, whatever
// the reason (an unknown passkey, another origin, a replayed or expired
// ceremony, a deleted account), so a caller cannot tell them apart.
var passkeySignInFailed = api.Response{Error: &api.APIError{Code: http.StatusUnauthorized, Message: "passkey sign-in failed"}}

// requirePasskeyRequest refuses a public passkey request that a cross-site
// form or script could send without a preflight: it needs X-Requested-With
// and a JSON content type (KTD10). Responses are never cached, since they
// carry a one-time challenge or tokens.
func requirePasskeyRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Requested-With") == "" {
			writeJSON(w, http.StatusForbidden, api.Response{
				Error: &api.APIError{Code: http.StatusForbidden, Message: "missing X-Requested-With header"},
			})
			return
		}
		if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, api.Response{
				Error: &api.APIError{Code: http.StatusUnsupportedMediaType, Message: "Content-Type must be application/json"},
			})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// passkeyCeremony is a begun ceremony: the id the finish request returns,
// and the options for navigator.credentials.create or get.
type passkeyCeremony struct {
	CeremonyID string `json:"ceremonyId"`
	Options    any    `json:"options"`
}

// passkeyFinish is a finish request: the ceremony id from begin and the
// browser's credential, passed to the passkey service as it came.
type passkeyFinish struct {
	CeremonyID string          `json:"ceremonyId"`
	Credential json.RawMessage `json:"credential"`
}

// decodePasskeyFinish reads a finish request, or answers 400 and returns
// false.
func decodePasskeyFinish(w http.ResponseWriter, r *http.Request) (passkeyFinish, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var req passkeyFinish
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validCeremonyID(req.CeremonyID) || len(req.Credential) == 0 {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "invalid request body"},
		})
		return req, false
	}
	return req, true
}

// handlePasskeyLoginBegin starts a discoverable sign-in: the browser offers
// any passkey it holds for this site.
func (s *Server) handlePasskeyLoginBegin(w http.ResponseWriter, r *http.Request) {
	assertion, ceremonyID, err := s.Passkeys.BeginLogin(r.Context())
	if err != nil {
		s.Logger.Error("beginning passkey sign-in", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to begin passkey sign-in"},
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: passkeyCeremony{CeremonyID: ceremonyID, Options: assertion}})
}

// handlePasskeyLoginFinish verifies the browser's response and signs the
// passkey's account in, with the same tokens, refresh cookie and session
// epoch as a password sign-in.
func (s *Server) handlePasskeyLoginFinish(w http.ResponseWriter, r *http.Request) {
	req, ok := decodePasskeyFinish(w, r)
	if !ok {
		return
	}

	res, err := s.Passkeys.FinishLogin(r.Context(), req.CeremonyID, req.Credential)
	if err != nil {
		if !errors.Is(err, passkey.ErrVerification) {
			s.Logger.Error("finishing passkey sign-in", "error", err)
			writeJSON(w, http.StatusInternalServerError, api.Response{
				Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to finish passkey sign-in"},
			})
			return
		}
		detail := "passkey: verification failed"
		if errors.Is(err, passkey.ErrCloneDetected) {
			detail = "passkey: signature counter went backwards on a device-bound passkey; the key may have been copied"
		}
		username := s.localUsername(res.UserID)
		s.logPasskeyRefusal(r, "sign-in", username, err)
		s.auditPasskeyLoginFailure(r, username, detail)
		writeJSON(w, http.StatusUnauthorized, passkeySignInFailed)
		return
	}

	user, err := s.AuthRegistry.GetUserByID("local", res.UserID)
	if err != nil {
		// The account was deleted after the ceremony verified.
		s.auditPasskeyLoginFailure(r, "", "passkey: account no longer exists")
		writeJSON(w, http.StatusUnauthorized, passkeySignInFailed)
		return
	}

	accessToken, _, err := s.issueSignInTokens(w, user, true /* cookieMode */, res.SessionEpoch)
	if err != nil {
		s.Logger.Error("failed to issue tokens", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to issue token"},
		})
		return
	}

	entry := s.newAuditEntry(r, user.Username, audit.ActionLogin, audit.ResultSuccess)
	entry.Detail = "passkey"
	if res.CloneWarning {
		entry.Detail = "passkey; signature counter went backwards on a synced passkey"
	}
	s.AuditLogger.Log(r.Context(), entry)

	writeJSON(w, http.StatusOK, api.Response{
		Data: map[string]any{
			"accessToken": accessToken,
			"expiresIn":   int(auth.AccessTokenLifetime.Seconds()),
		},
	})
}

// auditPasskeyLoginFailure records a failed passkey sign-in. The account is
// named when verification got far enough to know it, and is blank otherwise.
func (s *Server) auditPasskeyLoginFailure(r *http.Request, username, detail string) {
	entry := s.newAuditEntry(r, username, audit.ActionLogin, audit.ResultFailure)
	entry.Detail = detail
	s.AuditLogger.Log(r.Context(), entry)
}

// localUsername names the local account userID, or is empty when there is
// none: a passkey the server does not know names no account.
func (s *Server) localUsername(userID string) string {
	if userID == "" {
		return ""
	}
	u, err := s.AuthRegistry.GetUserByID("local", userID)
	if err != nil {
		return ""
	}
	return u.Username
}
