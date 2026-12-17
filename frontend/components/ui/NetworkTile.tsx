import { useCellFillHeight } from "@/components/ui/cell-fill.ts";
import { SparklineChart } from "@/components/ui/SparklineChart.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { formatMbps } from "@/lib/format.ts";

export interface NetworkTileProps {
  /** 95th-percentile receive throughput over the period, in Mbps. */
  rxP95: number;
  /** 95th-percentile transmit throughput over the period, in Mbps. */
  txP95: number;
  rxData?: ReadonlyArray<number | null> | null;
  txData?: ReadonlyArray<number | null> | null;
  /** Time-range label (e.g. "1h") shown next to the "p95" qualifier. */
  period: string;
  href?: string;
}

function Row({
  label,
  name,
  value,
  data,
}: {
  label: string;
  /** Full name of the series, read out with its latest value. */
  name: string;
  value: number;
  data?: ReadonlyArray<number | null> | null;
}) {
  return (
    <div
      style={{
        display: "flex",
        alignItems: "center",
        gap: "8px",
      }}
    >
      <span
        style={{
          fontSize: "12px",
          fontFamily: "var(--font-mono)",
          color: "var(--text-muted)",
          minWidth: "24px",
        }}
      >
        {label}
      </span>
      <span
        style={{
          fontSize: "20px",
          fontWeight: 500,
          color: "var(--text-primary)",
          fontFamily: "var(--font-mono)",
          fontVariantNumeric: "tabular-nums",
          minWidth: "42px",
          textAlign: "right",
        }}
      >
        {formatMbps(value)}
      </span>
      <span
        style={{
          fontSize: "12px",
          color: "var(--text-muted)",
        }}
      >
        Mbps
      </span>
      <div style={{ flex: 1, minWidth: 0 }}>
        {data && data.length >= 1 && (
          <SparklineChart
            data={data}
            color="var(--text-muted)"
            name={name}
            height={24}
          />
        )}
      </div>
    </div>
  );
}

// NetworkTile renders cluster-wide network throughput as two distinct rows —
// receive (RX) and transmit (TX) — each showing its 95th-percentile value over
// the selected time window plus a sparkline. It replaces the former Alerts tile
// in the dashboard's 2×2 metric grid; critical-alert visibility lives on the
// Cluster Health card.
export function NetworkTile({
  rxP95,
  txP95,
  rxData,
  txData,
  period,
  href,
}: NetworkTileProps) {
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
          Network I/O
        </span>
        <span
          style={{
            fontSize: "12px",
            fontFamily: "var(--font-mono)",
            color: "var(--text-muted)",
          }}
        >
          p95 · {period}
        </span>
      </div>
      <div style={{ display: "flex", flexDirection: "column", gap: "8px" }}>
        <Row label="RX" name="Network receive" value={rxP95} data={rxData} />
        <Row label="TX" name="Network transmit" value={txP95} data={txData} />
      </div>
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
