package monitor

import (
	"context"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/notifications"
)

type monitorDeliveryStore interface {
	CreateMonitorIncident(context.Context, contract.Monitor, string, int) (uuid.UUID, error)
}

// DeliveryFunc receives an eligible, successfully completed deterministic
// trigger. The provider response is never consulted to decide or format delivery.
type DeliveryFunc func(context.Context, contract.Monitor, contract.MonitorRun, func(context.Context) (*auth.User, contract.Decision, error)) error

// NewDelivery consumes the durable incident receipt before attempting a push.
// In an ambiguous send or crash the notification can be lost, never replayed.
func NewDelivery(store monitorDeliveryStore, notifier func() *notifications.NotificationService, retentionDays int) DeliveryFunc {
	return func(ctx context.Context, m contract.Monitor, r contract.MonitorRun, check func(context.Context) (*auth.User, contract.Decision, error)) error {
		rule := m.Config.Delivery
		if rule == (contract.DeliveryRule{}) {
			return nil
		}
		if !rule.Valid() || !rule.Incident || m.State != "active" || m.Config.Audience != "owner" || m.ClusterID != "local" ||
			m.OwnerID == "" || m.OwnerID != r.Scope.ActorID || r.Scope.ClusterID != m.ClusterID ||
			m.ID != r.MonitorID || m.Revision != r.Revision || check == nil || store == nil ||
			(rule.RecipientID != "" && rule.RecipientID != m.OwnerID) {
			return contract.ErrDispatchDenied
		}
		authorize := func(ctx context.Context) (*auth.User, error) {
			u, d, err := check(ctx)
			if err != nil || u == nil || u.ID != m.OwnerID || u.Provider != "local" || u.Scope != "" || u.KubernetesUsername == "" ||
				!d.Allowed || d.Level < 1 || d.Scope.ActorID != u.ID || d.Scope.ClusterID != m.ClusterID || ctx.Err() != nil {
				return nil, contract.ErrDispatchDenied
			}
			return u, nil
		}
		owner, err := authorize(ctx)
		if err != nil {
			return err
		}
		username := owner.KubernetesUsername
		id, err := store.CreateMonitorIncident(ctx, m, r.JobID, retentionDays)
		if err != nil || id == uuid.Nil || rule.ChannelID == "" {
			return err
		}

		// A grant can be revoked while the incident transaction is waiting.
		authorizePush := func(ctx context.Context) error {
			recipient, err := authorize(ctx)
			if err != nil || recipient.KubernetesUsername != username {
				return contract.ErrDispatchDenied
			}
			return nil
		}
		if err := authorizePush(ctx); err != nil {
			return err
		}
		if notifier == nil {
			return contract.ErrDispatchUnavailable
		}
		if err := notifier().NotifyMonitorIncident(ctx, rule.ChannelID, m.OwnerID, username, id, authorizePush); err != nil {
			if err == contract.ErrDispatchDenied {
				return err
			}
			return contract.ErrDispatchUnavailable
		}
		return nil
	}
}
