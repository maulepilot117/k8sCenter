package server

import (
	"context"
	"net/http"
	"time"

	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// ShadowInventory deliberately has no authorization or token-minting methods.
type ShadowInventory interface {
	ObserveIdentity(context.Context, access.Identity) (access.Principal, error)
}

// Only a new sign-in supplies fresh membership evidence. Refresh, step-up and
// re-issuance use issueTokenPairAt directly. The optional shadow write may
// fail without affecting a legacy session.
func (s *Server) startObservedSession(w http.ResponseWriter, user *auth.User, cookieMode bool, sessionID string) (string, string, error) {
	at := time.Now()
	if s.Pilot != nil {
		// Only verified sign-ins create a link. Refresh keeps the existing
		// family and can never promote cached claims to fresh evidence.
		if sessionID == "" {
			var err error
			sessionID, err = auth.NewSessionID()
			if err != nil {
				return "", "", err
			}
			if user.Provider == "local" {
				minted := *user
				s.TokenValidator.InvalidateEpoch(user.ID)
				minted.SessionEpoch, err = s.TokenValidator.CurrentEpoch(context.Background(), user.ID)
				if err != nil {
					return "", "", err
				}
				user = &minted
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), sessionScopeTimeout)
		defer cancel()
		observed := at
		if user.Provider != "local" {
			var err error
			observed, err = s.Pilot.Policy.DirectoryTime(ctx, at)
			if err != nil {
				return "", "", err
			}
		}
		identity, ok := user.ShadowIdentity(observed)
		if !ok {
			return "", "", access.ErrUnready
		}
		p, err := s.Pilot.Policy.ObserveIdentity(ctx, identity)
		if err != nil {
			return "", "", err
		}
		if p.Suspended {
			return "", "", access.ErrUnready
		}
		if err := s.Pilot.Policy.LinkAccessSession(ctx, sessionID, p.ID, user.ID, user.Provider); err != nil {
			return "", "", err
		}
		return s.issueTokenPairAt(w, user, cookieMode, at, sessionID)
	}
	token, refresh, err := s.issueTokenPairAt(w, user, cookieMode, at, sessionID)
	if err != nil || s.ShadowInventory == nil {
		return token, refresh, err
	}
	identity, ok := user.ShadowIdentity(at)
	if !ok {
		s.Logger.Warn("shadow inventory skipped sign-in without stable identity", "provider", user.Provider)
		return token, refresh, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := s.ShadowInventory.ObserveIdentity(ctx, identity); err != nil {
		// A database error can include provider subject or membership data.
		s.Logger.Warn("shadow inventory could not record sign-in", "provider", user.Provider)
	}
	return token, refresh, nil
}
