package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
)

// aiLiveSession looks up a refresh family without consuming it or retaining
// its bearer secret. A missing row (including during rotation) fails closed.
func aiLiveSession(sessions *auth.SessionStore, owner, sid string) auth.RefreshSession {
	var row auth.RefreshSession
	sessions.RangeSessions(func(candidate auth.RefreshSession) bool {
		if candidate.UserID != owner || candidate.SessionID != sid || !candidate.ExpiresAt.After(time.Now()) {
			return true
		}
		candidate.Token = ""
		row = candidate
		return false
	})
	return row
}

// NewAISessionResolver rechecks the initiating sign-in before background
// work. The returned deadline also bounds how long membership is usable.
func NewAISessionResolver(sessions *auth.SessionStore, registry *auth.ProviderRegistry, epochs auth.SessionEpochSource, keys *passkey.Service, policy PasskeyPolicySource, logger *slog.Logger) func(context.Context, string, string) (*auth.User, time.Time, error) {
	scope := &Server{Passkeys: keys, PasskeyPolicy: policy, Logger: logger}
	return func(ctx context.Context, owner, sid string) (*auth.User, time.Time, error) {
		var zero time.Time
		if owner == "" || sid == "" {
			return nil, zero, contract.ErrDispatchDenied
		}
		if sessions == nil || registry == nil || ctx.Err() != nil {
			return nil, zero, contract.ErrDispatchUnavailable
		}
		row := aiLiveSession(sessions, owner, sid)
		end := row.ExpiresAt
		var user *auth.User
		var err error
		ctx, cancel := context.WithTimeout(ctx, sessionScopeTimeout)
		defer cancel()
		switch row.Provider {
		case "local":
			if epochs == nil {
				return nil, zero, contract.ErrDispatchUnavailable
			}
			user, err = registry.GetUserByID("local", owner)
			if err != nil || user == nil || user.ID != owner || user.Provider != "local" {
				return nil, zero, contract.ErrDispatchDenied
			}
			restricted, err := scope.sessionScope(ctx, user)
			if err != nil {
				return nil, zero, contract.ErrDispatchUnavailable
			}
			if restricted != "" {
				return nil, zero, contract.ErrDispatchDenied
			}
			epoch, err := epochs.SessionEpoch(ctx, owner)
			if errors.Is(err, auth.ErrUserNotFound) {
				return nil, zero, contract.ErrDispatchDenied
			}
			if err != nil {
				return nil, zero, contract.ErrDispatchUnavailable
			}
			if epoch != row.SessionEpoch {
				return nil, zero, contract.ErrDispatchDenied
			}
		case "ldap":
			parts := strings.SplitN(owner, ":", 3)
			if len(parts) != 3 || parts[0] != "ldap" || parts[1] == "" || parts[2] == "" {
				return nil, zero, contract.ErrDispatchDenied
			}
			provider, ok := registry.GetCredential(parts[1])
			if !ok || provider.Type() != "ldap" {
				return nil, zero, contract.ErrDispatchDenied
			}
			directory, ok := provider.(interface {
				RevalidateMembership(context.Context, string, string) (*auth.User, error)
			})
			if !ok {
				return nil, zero, contract.ErrDispatchUnavailable
			}
			cached := row.CachedUser
			if cached == nil || cached.ID != owner || cached.Provider != row.Provider || cached.KubernetesUsername == "" {
				return nil, zero, contract.ErrDispatchDenied
			}
			user, err = directory.RevalidateMembership(ctx, parts[2], cached.KubernetesUsername)
			if errors.Is(err, auth.ErrLDAPTransient) || ctx.Err() != nil {
				return nil, zero, contract.ErrDispatchUnavailable
			}
			if err != nil || user == nil || user.KubernetesUsername != cached.KubernetesUsername {
				return nil, zero, contract.ErrDispatchDenied
			}
		case "oidc":
			parts := strings.SplitN(owner, ":", 3)
			if len(parts) != 3 || parts[0] != "oidc" || parts[1] == "" || parts[2] == "" {
				return nil, zero, contract.ErrDispatchDenied
			}
			if _, ok := registry.GetOIDC(parts[1]); !ok {
				return nil, zero, contract.ErrDispatchDenied
			}
			// OIDC rotation never asks the IdP. Only the original sign-in
			// attests to membership, for at most one access-token lifetime.
			until := row.LastRevalidated.Add(auth.AccessTokenLifetime)
			if row.CachedUser == nil || row.LastRevalidated.After(time.Now()) || !until.After(time.Now()) {
				return nil, zero, contract.ErrDispatchUnavailable
			}
			if until.Before(end) {
				end = until
			}
			user = row.CachedUser
		default:
			return nil, zero, contract.ErrDispatchDenied
		}
		if user == nil || user.ID != owner || user.Provider != row.Provider || user.Scope != "" {
			return nil, zero, contract.ErrDispatchDenied
		}
		if ctx.Err() != nil {
			return nil, zero, contract.ErrDispatchUnavailable
		}
		// Logout may have won while a directory or policy read was in flight.
		live := aiLiveSession(sessions, owner, sid)
		if live.Provider != row.Provider || live.SessionEpoch != row.SessionEpoch {
			return nil, zero, contract.ErrDispatchDenied
		}
		if live.Provider == "ldap" && (live.CachedUser == nil || live.CachedUser.KubernetesUsername != user.KubernetesUsername) {
			return nil, zero, contract.ErrDispatchDenied
		}
		if live.ExpiresAt.Before(end) {
			end = live.ExpiresAt
		}
		if !end.After(time.Now()) {
			return nil, zero, contract.ErrDispatchUnavailable
		}
		current := *user
		current.KubernetesGroups = slices.Clone(user.KubernetesGroups)
		current.Roles = slices.Clone(user.Roles)
		current.SessionID = sid
		current.SessionEpoch = row.SessionEpoch
		return &current, end, nil
	}
}
