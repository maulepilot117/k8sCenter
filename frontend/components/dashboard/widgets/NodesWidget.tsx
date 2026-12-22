import BarRow from "@/components/charts/BarRow.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import type { CoveredSummary } from "@/lib/dashboard/coverage.ts";
import { withheldReason } from "@/lib/dashboard/coverage.ts";
import { registerWidget } from "@/lib/dashboard/registry.ts";
import { useSourceState } from "@/lib/dashboard/use-source-state.ts";

/**
 * Node capacity: CPU, memory and readiness bars and the pod count, with a
 * readiness summary in the shell's action slot.
 *
 * Lifted from the pre-registry DashboardV2 card. As with cluster-health, the
 * island's `?? info?.nodeCount` fallback is dropped: WidgetHost guarantees the
 * summary is non-null before render, and `0 ?? x` is `0`, so the cluster-info
 * operand was unreachable and declaring that source would only gate this card
 * on an endpoint it never reads.
 */

interface SectionBarProps {
  label: string;
  withheld: string | undefined;
  value: number;
  max: number;
  suffix: string;
  color: string;
}

function SectionBar({
  label,
  withheld,
  value,
  max,
  suffix,
  color,
}: SectionBarProps) {
  return (
    <div title={withheld}>
      <BarRow
        label={label}
        value={withheld ? 0 : value}
        max={max}
        suffix={withheld ? "—" : suffix}
        color={color}
      />
    </div>
  );
}

function Nodes() {
  const s = useSourceState<CoveredSummary>("dashboard-summary").data;

  const nodeCount = s?.nodes.total ?? 0;
  const nodesReady = s?.nodes.ready ?? 0;
  const podCount = s?.pods.total ?? 0;
  const cpuPct = Math.round(s?.cpu?.percentage ?? 0);
  const memPct = Math.round(s?.memory?.percentage ?? 0);

  // The host gates this card on `nodes` only; CPU, memory and pods are other
  // sections. CPU and memory go unobserved on a remote cluster, and on a local
  // one without Prometheus. Their bars go empty with an em-dash and the reason
  // as a tooltip rather than showing the backend's placeholder 0%.
  const cpuWithheld = withheldReason(s, "cpu") ?? undefined;
  const memWithheld = withheldReason(s, "memory") ?? undefined;
  const podsWithheld = withheldReason(s, "pods") ?? undefined;

  return (
    <WidgetShell
      title="Nodes"
      action={
        nodeCount > 0 ? (
          <span
            style={{
              fontSize: "12px",
              color:
                nodesReady === nodeCount
                  ? "var(--text-muted)"
                  : "var(--warning)",
              fontVariantNumeric: "tabular-nums",
            }}
          >
            {nodesReady} ready
            {nodeCount > nodesReady
              ? ` · ${nodeCount - nodesReady} not ready`
              : ""}
          </span>
        ) : undefined
      }
    >
      {nodeCount === 0 ? (
        <div
          style={{
            color: "var(--text-muted)",
            fontSize: "13px",
            textAlign: "center",
            padding: "24px 0",
          }}
        >
          No node data available
        </div>
      ) : (
        <div>
          <SectionBar
            label="CPU"
            withheld={cpuWithheld}
            value={cpuPct}
            max={100}
            suffix={`${cpuPct}%`}
            color="var(--text-secondary)"
          />
          <SectionBar
            label="Memory"
            withheld={memWithheld}
            value={memPct}
            max={100}
            suffix={`${memPct}%`}
            color="var(--text-secondary)"
          />
          {/* A count, not a bar: the summary reports no pod capacity. */}
          <div
            title={podsWithheld}
            className="mb-3 flex justify-between gap-3 text-[13px]"
          >
            <span className="font-medium text-text-primary">Pods</span>
            <span className="font-mono text-xs tabular-nums text-text-secondary">
              {podsWithheld ? "—" : podCount}
            </span>
          </div>
          {/* Node readiness bar */}
          <BarRow
            label="Ready"
            value={nodesReady}
            max={nodeCount || 1}
            suffix={`${nodesReady}/${nodeCount}`}
            color={
              nodesReady === nodeCount
                ? "var(--text-secondary)"
                : "var(--warning)"
            }
          />
        </div>
      )}
      <a
        href="/cluster/nodes"
        className="mt-3 block text-xs text-accent no-underline"
      >
        View all nodes
      </a>
    </WidgetShell>
  );
}

registerWidget({
  id: "nodes",
  title: "Nodes",
  family: "cluster",
  scopes: ["overview"],
  sources: ["dashboard-summary"],
  minW: 3,
  minH: 4,
  defaultW: 4,
  defaultH: 6,
  // Normal only: this card has one rendering. `modes` declares what a
  // widget actually implements, and a compact variant would be new UI that
  // D5's verbatim-extraction rule forbids. pickMode falls back toward
  // normal from both directions, so a small box still renders correctly.
  modes: ["normal"],
  render: () => <Nodes />,
});
