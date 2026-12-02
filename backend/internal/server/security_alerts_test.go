package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/kubecenter/kubecenter/internal/notifications"
)

// recordedAlert is one EmitSecurityAlert call.
type recordedAlert struct {
	userID      string
	event       notifications.SecurityEvent
	passkeyName string
	ctxErr      error
}

// alertRecorder records security alerts instead of writing them; err, when
// set, is returned from every call.
type alertRecorder struct {
	mu     sync.Mutex
	alerts []recordedAlert
	err    error
}

func (a *alertRecorder) EmitSecurityAlert(ctx context.Context, userID string, event notifications.SecurityEvent, passkeyName string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, recordedAlert{userID, event, passkeyName, ctx.Err()})
	return a.err
}

func (a *alertRecorder) snapshot() []recordedAlert {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]recordedAlert(nil), a.alerts...)
}

// New sends security alerts through the notification centre when it is
// configured, and leaves the field a true nil interface otherwise.
func TestNew_WiresSecurityAlerts(t *testing.T) {
	base := testServer(t)
	if base.SecurityAlerts != nil {
		t.Errorf("without a notification centre SecurityAlerts = %T; want nil", base.SecurityAlerts)
	}
	svc := notifications.NewService(nil, nil, nil, nil, base.Logger)
	srv := New(Deps{
		Config: base.Config, Logger: base.Logger, TokenManager: base.TokenManager,
		LocalAuth: base.LocalAuth, AuthRegistry: base.AuthRegistry, Sessions: base.Sessions,
		AuditLogger: base.AuditLogger, RateLimiter: base.RateLimiter, ReadyFn: func() bool { return true },
		NotifCenterHandler: &notifications.Handler{}, NotifCenterService: svc,
	})
	if got, ok := srv.SecurityAlerts.(*notifications.NotificationService); !ok || got != svc {
		t.Errorf("SecurityAlerts = %T; want the notification service", srv.SecurityAlerts)
	}
}

// alertSecurity sends after the change commits even when the request was
// cancelled meanwhile, logs a failure instead of returning it, and does
// nothing without a sender.
func TestAlertSecurity(t *testing.T) {
	srv := testServer(t)
	srv.alertSecurity(t.Context(), "u1", notifications.SecurityPasskeyAdded, "Laptop") // nil sender: no panic

	var logs bytes.Buffer
	srv.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	rec := &alertRecorder{}
	srv.SecurityAlerts = rec
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	srv.alertSecurity(cancelled, "u1", notifications.SecurityPasskeyAdded, "Laptop")
	got := rec.snapshot()
	if len(got) != 1 || got[0].userID != "u1" || got[0].event != notifications.SecurityPasskeyAdded || got[0].passkeyName != "Laptop" {
		t.Fatalf("alerts = %+v; want one passkey_added for u1 naming Laptop", got)
	}
	if got[0].ctxErr != nil {
		t.Errorf("the alert ran on a cancelled context (%v); a client disconnect must not drop it", got[0].ctxErr)
	}

	rec.err = errors.New("database unavailable")
	srv.alertSecurity(t.Context(), "u1", notifications.SecurityPasskeyRemoved, "")
	if !strings.Contains(logs.String(), "sending security alert") || !strings.Contains(logs.String(), "database unavailable") {
		t.Errorf("a failed alert was not logged: %q", logs.String())
	}
}
