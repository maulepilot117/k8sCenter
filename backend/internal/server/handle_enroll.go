package server

// handle_enroll.go — enrollment links (passkey plan U19; R10–R12, R20–R22;
// F2, F5; AE3; KTD11).
//
// An admin issues a link with POST /users/{id}/enrollment-link, behind a
// step-up window. The link's holder registers a passkey with the public
// POST /auth/passkey/enroll/begin and /finish, which sit with passkey
// sign-in behind its limiter and header checks, and is signed in. The token
// travels in request bodies only, never in a URL path or query, so request
// logs never hold it, and it never enters the audit log.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/notifications"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// enrollmentLinkIssued answers an issued link. URL is shown to the admin
// once, to hand over; the token is its fragment.
type enrollmentLinkIssued struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// enrollLinkInvalid is the one body every unusable link gets, whatever the
// reason (unknown, expired, used, superseded, its account deleted), so a
// caller cannot tell them apart.
var enrollLinkInvalid = api.Response{Error: &api.APIError{
	Code:    http.StatusBadRequest,
	Message: "this enrollment link is invalid or has expired; ask an administrator for a new one",
}}

// errNoEnrollOrigin refuses a link while no origin is configured for it to
// point at.
var errNoEnrollOrigin = errors.New("passkeys are not configured")

// issueEnrollmentLink issues an enrollment link for account id on caller's
// behalf, superseding the account's earlier one, and audits the issue
// (never the token). The caller sets Cache-Control: no-store on the
// response that carries the link.
func (s *Server) issueEnrollmentLink(r *http.Request, caller *auth.User, id string) (enrollmentLinkIssued, error) {
	origins := s.Config.Auth.Passkeys.Origins
	if len(origins) == 0 {
		return enrollmentLinkIssued{}, errNoEnrollOrigin
	}
	token, link, err := s.Passkeys.IssueEnrollmentLink(r.Context(), id, auth.LinkPurposeEnroll, caller.Username)
	if err != nil {
		return enrollmentLinkIssued{}, err
	}
	entry := s.newAuditEntry(r, caller.Username, audit.ActionEnrollmentLinkIssue, audit.ResultSuccess)
	entry.ResourceKind = "User"
	entry.ResourceName = id
	entry.Detail = "expires " + link.ExpiresAt.UTC().Format(time.RFC3339)
	s.AuditLogger.Log(r.Context(), entry)
	return enrollmentLinkIssued{
		URL:       strings.TrimRight(origins[0], "/") + "/enroll#" + token,
		ExpiresAt: link.ExpiresAt,
	}, nil
}

// handleIssueEnrollmentLink issues an enrollment link for a local account,
// superseding its earlier one. Onboarding and recovery use the same link
// (R10, R12); issuing it changes nothing else on the account.
func (s *Server) handleIssueEnrollmentLink(w http.ResponseWriter, r *http.Request) {
	caller, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
		return
	}
	issued, err := s.issueEnrollmentLink(r, caller, chi.URLParam(r, "id"))
	switch {
	case errors.Is(err, errNoEnrollOrigin):
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: err.Error()},
		})
		return
	case errors.Is(err, auth.ErrUserNotFound):
		writeJSON(w, http.StatusNotFound, api.Response{
			Error: &api.APIError{Code: http.StatusNotFound, Message: "user not found"},
		})
		return
	case err != nil:
		s.Logger.Error("issuing enrollment link", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to issue an enrollment link"},
		})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, api.Response{Data: issued})
}

// enrollRequest is an enrollment begin or finish request. Begin reads only
// the token.
type enrollRequest struct {
	Token string `json:"token"`
	passkeyFinish
	Name string `json:"name"`
}

func decodeEnrollRequest(w http.ResponseWriter, r *http.Request) (enrollRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthBodySize)
	var req enrollRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "invalid request body"},
		})
		return req, false
	}
	return req, true
}

// handleEnrollBegin starts registering a passkey with an enrollment link.
// The link is checked, not used, so a cancelled ceremony does not burn it.
func (s *Server) handleEnrollBegin(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeEnrollRequest(w, r)
	if !ok {
		return
	}
	creation, ceremonyID, err := s.Passkeys.BeginEnrollment(r.Context(), req.Token)
	if errors.Is(err, auth.ErrEnrollmentLinkInvalid) || errors.Is(err, auth.ErrUserNotFound) {
		writeJSON(w, http.StatusBadRequest, enrollLinkInvalid)
		return
	}
	if err != nil {
		s.Logger.Error("beginning enrollment", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to begin enrollment"},
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: passkeyCeremony{CeremonyID: ceremonyID, Options: creation}})
}

// handleEnrollFinish registers the passkey, uses the link and signs its
// holder in. Every other session of the account ends and its owner is
// alerted (R12, R20, R21); when the account had a password, the first
// passkey turns it off and the owner is told (KTD11).
func (s *Server) handleEnrollFinish(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeEnrollRequest(w, r)
	if !ok {
		return
	}
	if !validCeremonyID(req.CeremonyID) || len(req.Credential) == 0 {
		writeJSON(w, http.StatusBadRequest, api.Response{
			Error: &api.APIError{Code: http.StatusBadRequest, Message: "invalid request body"},
		})
		return
	}
	ctx := r.Context()

	// Whether the account had a password, for the alerts.
	owner, err := s.Passkeys.EnrollmentLinkOwner(ctx, req.Token)
	var rec *auth.UserRecord
	if err == nil {
		rec, err = s.LocalAuth.Store().GetByID(ctx, owner)
	}
	if errors.Is(err, auth.ErrEnrollmentLinkInvalid) || errors.Is(err, auth.ErrUserNotFound) {
		writeJSON(w, http.StatusBadRequest, enrollLinkInvalid)
		return
	}
	if err != nil {
		s.Logger.Error("reading the account an enrollment link is for", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read the account; try again"},
		})
		return
	}
	hadPassword := rec.PasswordPHC != nil

	cred, _, err := s.Passkeys.FinishEnrollment(ctx, req.Token, req.CeremonyID, req.Credential, req.Name)
	if err != nil {
		s.refuseEnrollment(w, r, rec.Username, err)
		return
	}
	user, err := s.AuthRegistry.GetUserByID("local", cred.UserID)
	var token string
	if err == nil {
		// A new sign-in session at the epoch the link moved, read afresh.
		token, _, err = s.issueTokenPair(w, user, true /* cookieMode */)
	}
	if err != nil {
		// The passkey is stored and the link used; the holder signs in with
		// the passkey.
		s.Logger.Error("signing in after enrollment", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "your passkey was added, but signing you in failed; sign in with it"},
		})
		return
	}

	entry := s.newAuditEntry(r, rec.Username, audit.ActionEnrollmentLinkUse, audit.ResultSuccess)
	entry.ResourceName = cred.ID
	entry.Detail = "passkey: " + cred.Name
	if hadPassword {
		entry.Detail += "; password sign-in turned off"
	}
	s.AuditLogger.Log(ctx, entry)
	s.alertSecurity(ctx, owner, notifications.SecurityEnrollmentLinkUsed, cred.Name)
	if hadPassword {
		s.alertSecurity(ctx, owner, notifications.SecurityPasswordRemoved, "")
	}
	writeJSON(w, http.StatusOK, api.Response{Data: sessionTokens{
		AccessToken: token, ExpiresIn: int(auth.AccessTokenLifetime.Seconds()),
	}})
}

// refuseEnrollment answers an enrollment finish that stored no passkey,
// auditing the ones the browser's response caused.
func (s *Server) refuseEnrollment(w http.ResponseWriter, r *http.Request, username string, err error) {
	if errors.Is(err, auth.ErrEnrollmentLinkInvalid) {
		writeJSON(w, http.StatusBadRequest, enrollLinkInvalid)
		return
	}
	status, message, detail := http.StatusInternalServerError, "failed to add the passkey", ""
	switch {
	case errors.Is(err, auth.ErrPasskeyNameInvalid):
		status, message = http.StatusBadRequest, auth.ErrPasskeyNameInvalid.Error()
	case errors.Is(err, passkey.ErrVerification):
		status, message, detail = http.StatusBadRequest, "the passkey could not be verified", "passkey registration failed"
	case errors.Is(err, auth.ErrDuplicatePasskey):
		status, message, detail = http.StatusConflict, "this passkey is already registered", "passkey already registered"
	default:
		s.Logger.Error("finishing enrollment", "error", err)
	}
	if detail != "" {
		entry := s.newAuditEntry(r, username, audit.ActionEnrollmentLinkUse, audit.ResultFailure)
		entry.Detail = detail
		s.AuditLogger.Log(r.Context(), entry)
	}
	writeJSON(w, status, api.Response{Error: &api.APIError{Code: status, Message: message}})
}
