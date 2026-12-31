package alerting

import (
	"context"
	"errors"

	"github.com/kubecenter/kubecenter/internal/auth"
)

// AlertCountAdapter implements resources.AlertCounter using the alerting Store.
// It counts only the alerts the request's user may see, by the same rule as
// GET /alerts, so a dashboard count never reveals hidden namespaces.
type AlertCountAdapter struct {
	Store              Store
	ReadableNamespaces func(ctx context.Context, user *auth.User) (namespaces []string, all bool, err error)
}

// ActiveAlertCounts returns the number of active and critical alerts.
func (a *AlertCountAdapter) ActiveAlertCounts(ctx context.Context) (active int, critical int, err error) {
	// Equivalent to ActiveAlertCountsExcluding with no exclusions.
	return a.ActiveAlertCountsExcluding(ctx)
}

// ActiveAlertCountsExcluding returns active and critical alert counts, skipping
// any alert whose AlertName matches one of the provided excludeAlertNames.
// This is used by the cluster health signal to filter always-firing heartbeat
// alerts (e.g. Watchdog, DeadMansSwitch) so they don't depress the health score.
func (a *AlertCountAdapter) ActiveAlertCountsExcluding(ctx context.Context, excludeAlertNames ...string) (active int, critical int, err error) {
	_, _, active, critical, err = a.DashboardAlertCounts(ctx, excludeAlertNames...)
	return
}

// DashboardAlertCounts computes the tile and heartbeat-filtered health
// totals over a single authorized snapshot.
func (a *AlertCountAdapter) DashboardAlertCounts(ctx context.Context, excludeAlertNames ...string) (raw, rawCritical, active, critical int, err error) {
	user, ok := auth.UserFromContext(ctx)
	if !ok {
		return 0, 0, 0, 0, errors.New("alert counts need a signed-in user")
	}
	visible, err := visibleNamespaces(ctx, a.ReadableNamespaces, user)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	alerts, err := a.Store.ActiveAlerts(ctx)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	excluded := make(map[string]struct{}, len(excludeAlertNames))
	for _, name := range excludeAlertNames {
		excluded[name] = struct{}{}
	}
	for _, alert := range alerts {
		if visible != nil && !visible(alert.Namespace) {
			continue
		}
		raw++
		if alert.Severity == "critical" {
			rawCritical++
		}
		if _, skip := excluded[alert.AlertName]; skip {
			continue
		}
		active++
		if alert.Severity == "critical" {
			critical++
		}
	}
	return raw, rawCritical, active, critical, nil
}
