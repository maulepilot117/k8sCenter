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
//
// An admin also sees a user's passkeys with GET /users/{id}/passkeys and
// revokes them with DELETE /users/{id}/passkeys[/{passkeyID}] (R19, KTD17),
// optionally issuing a link in the same request (?enrollmentLink=1): the way
// back in for a user who lost every passkey (F5).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

var (
	// errNoEnrollOrigin refuses a link while no passkey hostname is in force
	// for it to point at.
	errNoEnrollOrigin = errors.New("passkeys are not set up yet: save the passkey hostname under Settings > Authentication first")
	// errEnrollOriginUnreadable wraps a failed read of the saved hostname.
	errEnrollOriginUnreadable = errors.New("reading the passkey hostname")
)

// enrollOrigin is the origin an enrollment link points at: the first origin
// of the hostname in force. It is errNoEnrollOrigin before a hostname is
// saved and wraps errEnrollOriginUnreadable when it cannot be read.
func (s *Server) enrollOrigin(ctx context.Context) (string, error) {
	rp, err := s.passkeyHostname(ctx)
	switch {
	case errors.Is(err, passkey.ErrNotConfigured):
		return "", errNoEnrollOrigin
	case err != nil:
		return "", fmt.Errorf("%w: %w", errEnrollOriginUnreadable, err)
	case len(rp.Origins) == 0:
		return "", errNoEnrollOrigin
	}
	return rp.Origins[0], nil
}

// issueEnrollmentLink issues an enrollment link for account id on caller's
// behalf, superseding the account's earlier one, and audits the issue
// (never the token). The caller sets Cache-Control: no-store on the
// response that carries the link.
func (s *Server) issueEnrollmentLink(r *http.Request, caller *auth.User, id string, pendingOnly bool) (enrollmentLinkIssued, error) {
	origin, err := s.enrollOrigin(r.Context())
	if err != nil {
		return enrollmentLinkIssued{}, err
	}
	var token string
	var link auth.EnrollmentLink
	if pendingOnly {
		token, link, err = s.Passkeys.IssuePendingEnrollmentLink(r.Context(), id, caller.Username)
	} else {
		token, link, err = s.Passkeys.IssueEnrollmentLink(r.Context(), id, auth.LinkPurposeEnroll, caller.Username)
	}
	if err != nil {
		return enrollmentLinkIssued{}, err
	}
	return s.linkIssued(r, caller, origin, token, link), nil
}

// linkIssued audits an issued link (never its token) and builds the URL,
// at origin, that the admin hands over.
func (s *Server) linkIssued(r *http.Request, caller *auth.User, origin, token string, link auth.EnrollmentLink) enrollmentLinkIssued {
	entry := s.newAuditEntry(r, caller.Username, audit.ActionEnrollmentLinkIssue, audit.ResultSuccess)
	entry.ResourceKind = "User"
	entry.ResourceName = link.UserID
	entry.Detail = "expires " + link.ExpiresAt.UTC().Format(time.RFC3339)
	s.AuditLogger.Log(r.Context(), entry)
	return enrollmentLinkIssued{
		URL:       strings.TrimRight(origin, "/") + "/enroll#" + token,
		ExpiresAt: link.ExpiresAt,
	}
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
	// Existing recovery clients send no query. An invalid precondition must
	// never fall through to unrestricted recovery.
	if r.URL.RawQuery != "" && r.URL.RawQuery != "pendingOnly=1" {
		clusterRequestError(w, http.StatusBadRequest, "invalid enrollment request")
		return
	}
	issued, err := s.issueEnrollmentLink(r, caller, chi.URLParam(r, "id"), r.URL.RawQuery == "pendingOnly=1")
	switch {
	case errors.Is(err, auth.ErrEnrollmentComplete):
		clusterRequestError(w, http.StatusConflict, "This account is no longer awaiting enrollment. Reopen pending enrollments.")
		return
	case errors.Is(err, errNoEnrollOrigin):
		writePasskeysNotConfigured(w, err.Error())
		return
	case errors.Is(err, errEnrollOriginUnreadable):
		s.writePasskeysUnreadable(w, err)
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
		s.logPasskeyRefusal(r, "enrollment", username, err)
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

// handleListUserPasskeys lists a local account's passkeys for an admin, to
// revoke one (R18, R19).
func (s *Server) handleListUserPasskeys(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := s.LocalAuth.Store().GetByID(r.Context(), id); errors.Is(err, auth.ErrUserNotFound) {
		writeJSON(w, http.StatusNotFound, api.Response{
			Error: &api.APIError{Code: http.StatusNotFound, Message: "user not found"},
		})
		return
	} else if err != nil {
		s.Logger.Error("looking up a user for their passkeys", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to read the user"},
		})
		return
	}
	creds, err := s.Passkeys.Passkeys(r.Context(), id)
	if err != nil {
		s.Logger.Error("listing a user's passkeys", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not read the user's passkeys; try again"},
		})
		return
	}
	out := make([]passkeySummary, 0, len(creds))
	for _, c := range creds {
		out = append(out, s.summarizePasskey(c))
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, api.Response{Data: out, Metadata: &api.Metadata{Total: len(out)}})
}

// passkeysRevoked answers a revocation.
type passkeysRevoked struct {
	Revoked        int                   `json:"revoked"`
	EnrollmentLink *enrollmentLinkIssued `json:"enrollmentLink,omitempty"`
}

// reasonLastAdminPasskeys is the 409 reason for a revocation that would
// leave no admin able to sign in; the client offers to issue a link with it.
const reasonLastAdminPasskeys = "last_admin_passkeys"

// handleRevokeUserPasskeys revokes one of a local account's passkeys, or all
// of them on the route without a passkey id (R19, KTD17). The account's
// sessions end and its owner is alerted about each passkey (R20, R21).
// ?enrollmentLink=1 also issues a link in the same transaction, which is
// what lets the last admin able to sign in be revoked. Admins revoke their
// own passkeys from their account page, where the last one is kept (R8).
func (s *Server) handleRevokeUserPasskeys(w http.ResponseWriter, r *http.Request) {
	caller, ok := auth.UserFromContext(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, api.Response{
			Error: &api.APIError{Code: http.StatusUnauthorized, Message: "not authenticated"},
		})
		return
	}
	id := chi.URLParam(r, "id")
	if caller.ID == id {
		writeJSON(w, http.StatusConflict, api.Response{
			Error: &api.APIError{Code: http.StatusConflict, Message: "manage your own passkeys from your account page"},
		})
		return
	}
	issuer, origin := "", ""
	if r.URL.Query().Get("enrollmentLink") == "1" {
		var err error
		origin, err = s.enrollOrigin(r.Context())
		switch {
		case errors.Is(err, errNoEnrollOrigin):
			writePasskeysNotConfigured(w, err.Error())
			return
		case err != nil:
			s.writePasskeysUnreadable(w, err)
			return
		}
		issuer = caller.Username
	}

	rev, err := s.Passkeys.RevokePasskeys(r.Context(), id, chi.URLParam(r, "passkeyID"), issuer)
	switch {
	case errors.Is(err, auth.ErrUserNotFound):
		writeJSON(w, http.StatusNotFound, api.Response{
			Error: &api.APIError{Code: http.StatusNotFound, Message: "user not found"},
		})
		return
	case errors.Is(err, auth.ErrPasskeyNotFound):
		writeJSON(w, http.StatusNotFound, api.Response{
			Error: &api.APIError{Code: http.StatusNotFound, Message: "passkey not found"},
		})
		return
	case errors.Is(err, auth.ErrLastAdminPasskeys):
		writeJSON(w, http.StatusConflict, api.Response{
			Error: &api.APIError{Code: http.StatusConflict, Message: err.Error(), Reason: reasonLastAdminPasskeys},
		})
		return
	case err != nil:
		s.Logger.Error("revoking passkeys", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to revoke passkeys"},
		})
		return
	}
	// The account's tokens stop on their next request.
	s.TokenValidator.InvalidateEpoch(id)

	for _, c := range rev.Revoked {
		entry := s.newAuditEntry(r, caller.Username, audit.ActionPasskeyRevoke, audit.ResultSuccess)
		entry.ResourceKind = "Passkey"
		entry.ResourceName = c.ID
		entry.Detail = fmt.Sprintf("%q revoked from user %s", c.Name, id)
		s.AuditLogger.Log(r.Context(), entry)
		s.alertSecurity(r.Context(), id, notifications.SecurityPasskeyRemovedByAdmin, c.Name)
	}
	if len(rev.Revoked) == 0 {
		// Nothing to revoke, but the account's sessions still ended.
		entry := s.newAuditEntry(r, caller.Username, audit.ActionPasskeyRevoke, audit.ResultSuccess)
		entry.ResourceKind = "User"
		entry.ResourceName = id
		entry.Detail = "no passkeys to revoke; the account's sessions ended"
		s.AuditLogger.Log(r.Context(), entry)
	}

	out := passkeysRevoked{Revoked: len(rev.Revoked)}
	if rev.Link != nil {
		issued := s.linkIssued(r, caller, origin, rev.LinkToken, *rev.Link)
		out.EnrollmentLink = &issued
		w.Header().Set("Cache-Control", "no-store")
	}
	writeJSON(w, http.StatusOK, api.Response{Data: out})
}
