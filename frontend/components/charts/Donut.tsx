import type { ReactNode } from "react";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import ChartFrame from "./ChartFrame.tsx";

export interface DonutSegment {
  value: number;
  color: string;
  /** Names the segment in the donut's accessible label. */
  label?: string;
  /** Fills the ring when there is nothing to plot: named without its value. */
  placeholder?: boolean;
}

interface DonutProps {
  segments: DonutSegment[];
  size?: number;
  thickness?: number;
  /** content rendered in the hole (count + caption) */
  center?: ReactNode;
}

/** The label names every labelled segment with its value, drawn or not. */
function donutLabel(segments: DonutSegment[]): string {
  const named = segments.filter((s) => s.label);
  if (named.length === 0) return "No data";
  return named
    .map((s) => (s.placeholder ? s.label : `${s.label}: ${s.value}`))
    .join(", ");
}

/** Status donut: a ring of coloured sectors with `center` in the hole. Pod/workload status. */
export default function Donut({
  segments,
  size = 108,
  thickness = 15,
  center,
}: DonutProps) {
  // A fixed ring needs no chart engine, tooltip or animation.
  const client = useIsClient();
  const rows = segments.filter((s) => s.value > 0);
  const total = rows.reduce((sum, s) => sum + s.value, 0);
  const width = Math.min(thickness, size / 2);
  let offset = 0;

  return (
    <ChartFrame
      preset="tile"
      kind="donut"
      label={donutLabel(segments)}
      width={size}
      height={size}
    >
      {client && total > 0 && (
        <svg width={size} height={size} aria-hidden="true" fill="none">
          <g transform={`rotate(-90 ${size / 2} ${size / 2})`}>
            {rows.map((row) => {
              const start = offset;
              offset += row.value;
              return (
                <circle
                  key={start}
                  cx={size / 2}
                  cy={size / 2}
                  r={(size - width) / 2}
                  stroke={row.color}
                  strokeWidth={width}
                  pathLength={total}
                  strokeDasharray={`${row.value} ${total - row.value}`}
                  strokeDashoffset={-start}
                />
              );
            })}
          </g>
        </svg>
      )}
      <div
        style={{
          position: "absolute",
          inset: `${thickness}px`,
          display: "flex",
          flexDirection: "column",
          alignItems: "center",
          justifyContent: "center",
        }}
      >
        {center}
      </div>
    </ChartFrame>
  );
}
