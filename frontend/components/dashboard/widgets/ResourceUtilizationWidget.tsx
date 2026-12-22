import { useMemo } from "react";
import { ResourceAreaChart } from "@/components/charts/ResourceAreaChart.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { registerWidget } from "@/lib/dashboard/registry.ts";
import { useSourceState } from "@/lib/dashboard/use-source-state.ts";
import type { DashboardTrends } from "@/lib/dashboard/wire-types.ts";

/**
 * One legend key: a colour swatch and a series name.
 *
 * The island wrote this structure out twice, identical apart from the colour
 * and the label. Collapsing it is the one change this extraction makes to the
 * markup, and it renders the same DOM.
 */
function LegendKey({ color, label }: { color: string; label: string }) {
  return (
    <span
      style={{
        display: "flex",
        alignItems: "center",
        gap: "5px",
        fontSize: "12px",
        color: "var(--text-muted)",
      }}
    >
      <span
        style={{
          display: "inline-block",
          width: "8px",
          height: "8px",
          borderRadius: "2px",
          background: color,
        }}
      />
      {label}
    </span>
  );
}

/**
 * When the payload's newest grid step was taken, in epoch milliseconds: the
 * backend's `end`, or now when it sent none or one that does not parse.
 */
function trendsEnd(t: DashboardTrends | null | undefined): number {
  const end = t?.end ? Date.parse(t.end) : Number.NaN;
  return Number.isFinite(end) ? end : Date.now();
}

/**
 * CPU and memory utilisation over the selected window, as an area
 * chart with a two-key legend in the shell's action slot.
 *
 * Lifted from the pre-registry DashboardV2 card. The positional flex wrapper
 * is gone -- placement belongs to the grid, not the widget.
 */
function ResourceUtilization() {
  const state = useSourceState<DashboardTrends>("dashboard-trends");
  const t = state.data;
  // The series end when the backend ran the query, which it reports as `end`.
  // A backend that does not report it ran the query just before the payload
  // arrived, so the axis falls back to the arrival time; either way it moves
  // only when new data does.
  // biome-ignore lint/correctness/useExhaustiveDependencies: re-anchor on each new payload
  const end = useMemo(() => trendsEnd(t), [t]);

  return (
    <WidgetShell
      title="Resource utilization"
      action={
        <div style={{ display: "flex", alignItems: "center", gap: "12px" }}>
          <LegendKey color="var(--accent)" label="CPU" />
          <LegendKey color="var(--accent-secondary)" label="Memory" />
        </div>
      }
    >
      {t ? (
        <ResourceAreaChart
          cpuData={t.cpu ?? null}
          memData={t.memory ?? null}
          window={t.window}
          step={t.step}
          end={end}
        />
      ) : (
        // No payload is not an empty period.
        <p className="py-4 text-center text-xs text-text-muted">
          {state.error === null
            ? "Loading trends…"
            : "Trends could not be loaded."}
        </p>
      )}
    </WidgetShell>
  );
}

registerWidget({
  id: "resource-utilization",
  title: "Resource utilization",
  family: "cluster",
  scopes: ["overview"],
  sources: ["dashboard-trends"],
  // Optional, matching the metric tiles. Gating on trends replaced the whole
  // card with "Resource Utilization could not be loaded." where the island
  // rendered ResourceAreaChart's own empty state -- a fidelity break on the
  // error path, which the D5b visual comparison exercises the happy path of
  // and would never catch. ResourceAreaChart already takes `null` for both
  // series, so the chart renders its placeholder exactly as before.
  optionalSources: ["dashboard-trends"],
  minW: 4,
  minH: 4,
  defaultW: 7,
  defaultH: 6,
  // Normal only -- one rendering in the island; see NodesWidget. A chart
  // needs width to be readable, but "expanded" would have to render
  // something different to be worth declaring.
  modes: ["normal"],
  render: () => <ResourceUtilization />,
});
