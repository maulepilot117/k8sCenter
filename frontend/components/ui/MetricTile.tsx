import { useCellFillHeight } from "@/components/ui/cell-fill.ts";
import { SparklineChart } from "@/components/ui/SparklineChart.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";

export interface MetricTileProps {
  label: string;
  value: string;
  unit?: string;
  delta?: number | null; // positive = up, negative = down
  /** What `delta` compares against, e.g. "vs 2m ago" (see `deltaBaseline`). */
  deltaBaseline?: string | null;
  sparkData?: ReadonlyArray<number | null> | null;
  href?: string;
  /** Hover text on the value, e.g. why a withheld value shows a dash. */
  title?: string;
}

export function MetricTile({
  label,
  value,
  unit,
  delta,
  deltaBaseline,
  sparkData,
  href,
  title,
}: MetricTileProps) {
  const fillHeight = useCellFillHeight();
  const inner = (
    <WidgetShell padding={16}>
      <div
        style={{
          display: "flex",
          alignItems: "flex-start",
          justifyContent: "space-between",
          gap: "8px",
          marginBottom: "8px",
        }}
      >
        <span
          style={{
            fontSize: "13px",
            fontWeight: 500,
            color: "var(--text-secondary)",
          }}
        >
          {label}
        </span>
        {/* Neutral, not green/red: CPU or memory going up is not good news,
            so the colour would assert a judgement the number cannot make. */}
        {delta !== undefined && delta !== null && (
          <span
            style={{
              fontSize: "12px",
              fontFamily: "var(--font-mono)",
              fontVariantNumeric: "tabular-nums",
              color: "var(--text-muted)",
              whiteSpace: "nowrap",
            }}
          >
            <span style={{ color: "var(--text-secondary)" }}>
              {delta >= 0 ? "+" : "\u2212"}
              {Math.abs(delta)}%
            </span>
            {deltaBaseline && ` ${deltaBaseline}`}
          </span>
        )}
      </div>
      <div
        title={title}
        style={{
          display: "flex",
          alignItems: "baseline",
          gap: "4px",
          lineHeight: 1,
        }}
      >
        <span
          style={{
            fontSize: "28px",
            fontWeight: 500,
            letterSpacing: "-0.01em",
            color: "var(--text-primary)",
            fontFamily: "var(--font-mono)",
            fontVariantNumeric: "tabular-nums",
          }}
        >
          {value}
        </span>
        {unit && (
          <span
            style={{
              fontSize: "13px",
              color: "var(--text-muted)",
            }}
          >
            {unit}
          </span>
        )}
      </div>
      {sparkData && sparkData.length >= 1 && (
        <div style={{ marginTop: "12px" }}>
          <SparklineChart
            data={sparkData}
            // Graphite: the trend is context, and the health gauge is the one
            // place on the overview that carries colour.
            color="var(--text-muted)"
            name={label}
            height={30}
          />
        </div>
      )}
    </WidgetShell>
  );

  if (href) {
    return (
      <a
        href={href}
        style={{
          textDecoration: "none",
          color: "inherit",
          display: "block",
          ...fillHeight,
        }}
      >
        {inner}
      </a>
    );
  }
  return inner;
}
