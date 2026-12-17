import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { LOCAL_CLUSTER_ID, selectedCluster } from "@/lib/cluster.ts";
import { registerWidget } from "@/lib/dashboard/registry.ts";
import { useSourceState } from "@/lib/dashboard/use-source-state.ts";
import type { DashboardSummary } from "@/lib/dashboard/wire-types.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

/**
 * Firing alert counts: a critical line, a warning remainder, and a link out.
 *
 * Lifted from the pre-registry DashboardV2 card.
 */
function ActiveAlerts() {
  const s = useSourceState<DashboardSummary>("dashboard-summary").data;

  const activeAlerts = s?.alerts.active ?? 0;
  const criticalAlerts = s?.alerts.critical ?? 0;
  const warningAlerts = activeAlerts - criticalAlerts;
  // The Alerts page feeds stay local (R15): a link from a remote cluster's
  // card would open another cluster's alerts under this one's name.
  const cluster = useSignalValue(selectedCluster);
  const isRemote = cluster !== LOCAL_CLUSTER_ID;

  return (
    <WidgetShell
      title="Active alerts"
      action={
        activeAlerts > 0 ? (
          <span
            style={{
              fontSize: "12px",
              fontWeight: 500,
              fontVariantNumeric: "tabular-nums",
              padding: "2px 8px",
              borderRadius: "10px",
              background:
                criticalAlerts > 0 ? "var(--error-dim)" : "var(--warning-dim)",
              color: criticalAlerts > 0 ? "var(--error)" : "var(--warning)",
            }}
          >
            {activeAlerts} firing
          </span>
        ) : undefined
      }
    >
      {activeAlerts === 0 ? (
        <div
          style={{
            display: "flex",
            flexDirection: "column",
            alignItems: "center",
            gap: "8px",
            padding: "24px 0",
            color: "var(--text-muted)",
            fontSize: "12px",
            textAlign: "center",
          }}
        >
          <svg
            width="20"
            height="20"
            viewBox="0 0 24 24"
            fill="none"
            stroke="var(--success)"
            strokeWidth="1.5"
          >
            <path d="M22 11.08V12a10 10 0 1 1-5.93-9.14" />
            <polyline points="22 4 12 14.01 9 11.01" />
          </svg>
          <span>All clear</span>
        </div>
      ) : (
        <div style={{ display: "flex", flexDirection: "column", gap: "2px" }}>
          {/* Summary line */}
          {criticalAlerts > 0 && (
            <div
              style={{
                display: "flex",
                alignItems: "center",
                gap: "8px",
                padding: "8px 0",
                borderBottom: "1px solid var(--glass-border)",
                marginBottom: "8px",
              }}
            >
              <span
                style={{
                  width: "8px",
                  height: "8px",
                  borderRadius: "50%",
                  background: "var(--error)",
                  flexShrink: 0,
                }}
              />
              <span
                style={{
                  fontSize: "13px",
                  color: "var(--error)",
                  fontVariantNumeric: "tabular-nums",
                }}
              >
                {criticalAlerts} critical
              </span>
            </div>
          )}
          <div
            style={{
              fontSize: "12px",
              color: "var(--text-muted)",
              marginTop: "8px",
            }}
          >
            {warningAlerts > 0 && (
              <span>
                +{warningAlerts} warning{warningAlerts !== 1 ? "s" : ""}
              </span>
            )}
          </div>
          {!isRemote && (
            <a
              href="/alerting"
              style={{
                display: "block",
                marginTop: "12px",
                fontSize: "12px",
                color: "var(--accent)",
                textDecoration: "none",
              }}
            >
              View all alerts →
            </a>
          )}
        </div>
      )}
    </WidgetShell>
  );
}

registerWidget({
  id: "active-alerts",
  title: "Active alerts",
  family: "reliability",
  scopes: ["overview"],
  sources: ["dashboard-summary"],
  minW: 2,
  minH: 3,
  defaultW: 3,
  defaultH: 6,
  // Normal only, for the same reason as recent-events: this card has one
  // rendering in the island and D5 extracts it verbatim.
  modes: ["normal"],
  render: () => <ActiveAlerts />,
});
