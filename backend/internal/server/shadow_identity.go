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
