package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
)

// NewMonitorOwner requires a live local account. LDAP membership lookups
// cannot prove account eligibility or distinguish a reused DN. Sign-in
// claims alone cannot establish eligibility for unattended operation.
func NewMonitorOwner(users auth.UserStore, keys *passkey.Service, policy PasskeyPolicySource, logger *slog.Logger) func(context.Context, string, string) (*auth.User, error) {
	scope := &Server{Passkeys: keys, PasskeyPolicy: policy, Logger: logger}
	return func(ctx context.Context, id, mapped string) (*auth.User, error) {
		denied, unavailable := contract.ErrDispatchDenied, contract.ErrDispatchUnavailable
		if id == "" || mapped == "" || strings.Contains(id, ":") {
			return nil, denied
		}
		ctx, cancel := context.WithTimeout(ctx, sessionScopeTimeout)
		defer cancel()
		if ctx.Err() != nil {
			return nil, unavailable
		}
		if users == nil || keys == nil || policy == nil {
			return nil, unavailable
		}
		row, err := users.GetByID(ctx, id)
		if errors.Is(err, auth.ErrUserNotFound) {
			return nil, denied
		}
		if err != nil {
			return nil, unavailable
		}
		if row == nil || row.ID != id || row.K8sUsername != mapped {
			return nil, denied
		}
		current := &auth.User{ID: id, Provider: "local", KubernetesUsername: mapped, KubernetesGroups: row.K8sGroups}
		restricted, err := scope.sessionScope(ctx, current)
		if err != nil {
			return nil, unavailable
		}
		if restricted != "" {
			return nil, denied
		}
		if ctx.Err() != nil {
			return nil, unavailable
		}
		current.KubernetesGroups = slices.Clone(current.KubernetesGroups)
		return current, nil
	}
}
