import { useId } from "react";
import ChartFrame from "@/components/charts/ChartFrame.tsx";
import { CHART_TOKENS, formatValue } from "@/components/charts/chart-theme.ts";
import { isFiniteNumber } from "@/lib/format.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface SparklineProps {
  /** Oldest first. Null and non-finite entries are left out of the line. */
  data: ReadonlyArray<number | null>;
  /** What the series is, read out with its latest value, e.g. "CPU usage". */
  name?: string;
  /** Fixed pixel width. Omit to fill the container (default). */
  width?: number;
  height?: number;
  stroke?: string;
  /** area fill below the line (e.g. "color-mix(in srgb, var(--accent) 16%, transparent)") */
  fill?: string;
  /** Fill below the line with a gradient fading out from the stroke colour. */
  gradient?: boolean;
  strokeWidth?: number;
  /** true (default) = min/max scale to fit; false = treat values as 0..100 */
  normalize?: boolean;
}

/** Linear tile chart. The frame supplies the accessible name. */
export default function Sparkline({
  data,
  name = "Trend",
  width,
  height = 34,
  stroke = CHART_TOKENS.line,
  fill,
  gradient = false,
  strokeWidth = 1.8,
  normalize = true,
}: SparklineProps) {
  const gradientId = `spark-${useId()}`;

  const clean = data.filter(isFiniteNumber);
  const latest = clean[clean.length - 1];
  const client = useIsClient();
  // A non-scaling stroke keeps the same pixel width in narrow and wide tiles.
  // Duplicate a singleton so it still spans the entire tile.
  const values = clean.length === 1 ? [clean[0], clean[0]] : clean;
  // Avoid spreading a long series into Math.min/max. A constant positive
  // or negative series sits halfway up the tile, and zero sits at the base.
  let lo = normalize ? (clean[0] ?? 0) : 0;
  let hi = normalize ? lo : 100;
  for (const v of clean) {
    lo = Math.min(lo, v);
    hi = Math.max(hi, v);
  }
  const span = hi - lo;
  const y = (v: number) => {
    if (span === 0) return lo === 0 ? height - 2 : height / 2;
    // Opposite finite extrema can overflow when subtracted.
    const fraction = Number.isFinite(span)
      ? (hi - v) / span
      : (hi / 2 - v / 2) / (hi / 2 - lo / 2);
    return 2 + (height - 4) * fraction;
  };
  const points = values
    .map((v, i) => [(100 * i) / (values.length - 1), y(v)].join(","))
    .join(" ");
  const baseline = lo >= 0 ? height - 2 : hi <= 0 ? 2 : y(0);

  return (
    <ChartFrame
      preset="tile"
      kind="sparkline"
      label={
        latest === undefined
          ? name
          : `${name}, latest ${formatValue(latest, "number")}`
      }
      height={height}
      width={width}
      empty={clean.length === 0}
      emptyMessage={null}
    >
      {client && clean.length > 0 && (
        <svg
          aria-hidden="true"
          viewBox={`0 0 100 ${height}`}
          width="100%"
          height={height}
          preserveAspectRatio="none"
        >
          {gradient && (
            <defs>
              <linearGradient id={gradientId} x1="0" y1="0" x2="0" y2="1">
                <stop offset="0%" stopColor={stroke} stopOpacity={0.3} />
                <stop offset="100%" stopColor={stroke} stopOpacity={0} />
              </linearGradient>
            </defs>
          )}
          {(gradient || fill) && (
            <polygon
              points={`0,${baseline} ${points} 100,${baseline}`}
              fill={gradient ? `url(#${gradientId})` : fill}
            />
          )}
          <polyline
            points={points}
            fill="none"
            stroke={stroke}
            strokeWidth={strokeWidth}
            vectorEffect="non-scaling-stroke"
          />
        </svg>
      )}
    </ChartFrame>
  );
}
