package server

// handle_passkey_stepup.go — passkey step-up (passkey plan U10, KTD8).
//
// POST /auth/stepup/passkey/begin offers the caller's own passkeys and
// returns a ceremony bound to the caller's account and sign-in session;
// POST /auth/stepup/passkey/finish verifies the browser's response and opens
// a step-up window for that session. Only an account whose strongest method
// is a passkey may use it. Each begin spends one attempt of the per-user
// step-up allowance it shares with password and OIDC step-up (KTD10); a
// ceremony is consumed by its first finish, so finish attempts are bounded
// by begins.

import (
	"errors"
	"net/http"
	"slices"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/pkg/api"
)

// passkeyStepUpCaller returns the caller and their step-up methods when the
// caller may step up with a passkey, or writes the refusal and reports
// false.
func (s *Server) passkeyStepUpCaller(w http.ResponseWriter, r *http.Request) (*auth.User, []string, bool) {
	user, ok := stepUpCaller(w, r)
	if !ok {
		return nil, nil, false
	}
	methods, err := s.stepUpMethods(r.Context(), user)
	if err != nil {
		s.writeStepUpMethodsUnreadable(w, err)
		return nil, nil, false
	}
	if !slices.Contains(methods, auth.StepUpMethodPasskey) {
		writeStepUpMethodUnavailable(w, methods, "this account cannot confirm its identity with a passkey")
		return nil, nil, false
	}
	if user.SessionID == "" {
		writeSignInAgain(w)
		return nil, nil, false
	}
	w.Header().Set("Cache-Control", "no-store")
	return user, methods, true
}

// handleStepUpPasskeyBegin starts a passkey re-verification for the caller's
// sign-in session.
func (s *Server) handleStepUpPasskeyBegin(w http.ResponseWriter, r *http.Request) {
	user, _, ok := s.passkeyStepUpCaller(w, r)
	if !ok {
		return
	}
	if s.accountThrottle(w, r, "stepup", user.Provider+":"+user.ID, audit.ActionStepUp) {
		return
	}
	assertion, ceremonyID, err := s.Passkeys.BeginStepUp(r.Context(), user.ID, user.SessionID)
	if errors.Is(err, auth.ErrPasskeyNotFound) {
		// The account's last passkey was removed since its methods were read.
		s.refuseStepUpMethod(w, r, user, "this account cannot confirm its identity with a passkey")
		return
	}
	if err != nil {
		s.Logger.Error("beginning passkey step-up", "error", err)
		writeJSON(w, http.StatusInternalServerError, api.Response{
			Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to begin passkey confirmation"},
		})
		return
	}
	writeJSON(w, http.StatusOK, api.Response{Data: passkeyCeremony{CeremonyID: ceremonyID, Options: assertion}})
}

// handleStepUpPasskeyFinish verifies the caller's passkey and opens a step-up
// window for their sign-in session. The ceremony must have been begun by the
// same account and session.
func (s *Server) handleStepUpPasskeyFinish(w http.ResponseWriter, r *http.Request) {
	user, methods, ok := s.passkeyStepUpCaller(w, r)
	if !ok {
		return
	}
	req, ok := decodePasskeyFinish(w, r)
	if !ok {
		return
	}

	res, err := s.Passkeys.FinishStepUp(r.Context(), req.CeremonyID, user.ID, user.SessionID, req.Credential)
	if err != nil {
		if !errors.Is(err, passkey.ErrVerification) {
			s.Logger.Error("finishing passkey step-up", "error", err)
			writeJSON(w, http.StatusInternalServerError, api.Response{
				Error: &api.APIError{Code: http.StatusInternalServerError, Message: "failed to finish passkey confirmation"},
			})
			return
		}
		detail := "passkey re-verification failed"
		if errors.Is(err, passkey.ErrCloneDetected) {
			detail = "passkey re-verification failed: signature counter went backwards on a device-bound passkey; the key may have been copied"
		}
		s.logPasskeyRefusal(r, "step-up", user.Username, err)
		s.auditStepUpFailure(r, user.Username, detail)
		// 403, not 401, as for a wrong password: the caller is signed in.
		writeJSON(w, http.StatusForbidden, api.Response{
			Error: &api.APIError{Code: http.StatusForbidden, Message: "passkey verification failed", Reason: "step_up_failed"},
		})
		return
	}

	g, err := s.StepUpGrants.Grant(r.Context(), user.SessionID, user.ID, auth.StepUpMethodPasskey, auth.StepUpWindow)
	if err != nil {
		s.Logger.Error("opening step-up window", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.Response{
			Error: &api.APIError{Code: http.StatusServiceUnavailable, Message: "could not confirm your identity; try again"},
		})
		return
	}
	entry := s.newAuditEntry(r, user.Username, audit.ActionStepUp, audit.ResultSuccess)
	entry.Detail = "method: " + auth.StepUpMethodPasskey
	if res.CloneWarning {
		entry.Detail += "; signature counter went backwards on a synced passkey"
	}
	s.AuditLogger.Log(r.Context(), entry)
	writeJSON(w, http.StatusOK, api.Response{Data: newStepUpStatus(methods, g, true)})
}
