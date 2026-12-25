package notifications

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NotifyMonitorIncident has no free-form payload, feed entry, rules, digest,
// broadcasts or fallback channels. Only the operator-pinned device is eligible.
func (s *NotificationService) NotifyMonitorIncident(ctx context.Context, device, owner, username string, incident uuid.UUID, authorize func(context.Context) error) error {
	if s == nil || s.store == nil || s.fcm == nil {
		return errors.New("monitor push unavailable")
	}
	return s.store.monitorPush(ctx, device, owner, username, incident, authorize, s.fcm.SendToToken)
}

func (s *Store) monitorPush(ctx context.Context, device, owner, username string, incident uuid.UUID, authorize func(context.Context) error, send func(context.Context, string, Notification) error) error {
	if device == "" || owner == "" || username == "" || incident == uuid.Nil || authorize == nil {
		return ErrNotFound
	}
	// Hold just this registration against transfer/deletion through the bounded
	// send. Legacy registrations cannot receive links until re-registered.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var token string
		err := tx.QueryRow(ctx, `SELECT device_token FROM mobile_push_devices
			WHERE id=$1 AND owner_id=$2 AND user_id=$3 FOR SHARE`, device, owner, username).Scan(&token)
		if err != nil || token == "" {
			return ErrNotFound
		}
		n := Notification{Title: "Monitor incident opened", Message: "/observability/incidents/" + incident.String(), SuppressResourceFields: true}
		// The registration lock may have waited through a revocation.
		if err := authorize(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := send(ctx, token, n); err != nil {
			// FCM errors may include remote response bodies.
			return errors.New("monitor push failed")
		}
		return nil
	})
}
