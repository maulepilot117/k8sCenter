import { type ReactNode, useId } from "react";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import ChartFrame from "./ChartFrame.tsx";

interface RadialGaugeProps {
  /** 0..100; values outside are clamped. */
  percent: number;
  /** Side of the square frame, in px. */
  size: number;
  /** Ring thickness, in px. */
  thickness: number;
  color: string;
  /** Fades the ring from `color` to this colour, corner to corner. */
  secondaryColor?: string;
  /** Colour of the unfilled ring. */
  track?: string;
  /** Accessible name; states the value the ring shows. */
  label: string;
  /** Centre content, laid over the ring. */
  children?: ReactNode;
}

/**
 * A circular progress ring: one round-capped bar over a full-circle track,
 * starting at twelve o'clock and running clockwise. Cluster health, policy
 * compliance and ESO sync gauges all draw through this one component.
 */
export default function RadialGauge({
  percent,
  size,
  thickness,
  color,
  secondaryColor,
  track = "var(--bg-elevated)",
  label,
  children,
}: RadialGaugeProps) {
  const gradientId = `radial-gauge-${useId()}`;
  const client = useIsClient();
  const clamped = Math.max(0, Math.min(100, percent));
  const center = size / 2;
  const radius = center - 1 - thickness / 2;
  const fill = secondaryColor ? `url(#${gradientId})` : color;

  return (
    <ChartFrame
      preset="tile"
      kind="gauge"
      label={label}
      width={size}
      height={size}
    >
      {client && (
        <svg
          aria-hidden="true"
          width={size}
          height={size}
          viewBox={`0 0 ${size} ${size}`}
        >
          {secondaryColor && (
            <defs>
              <linearGradient id={gradientId} x1="1" y1="0" x2="0" y2="1">
                <stop offset="0%" stopColor={color} />
                <stop offset="100%" stopColor={secondaryColor} />
              </linearGradient>
            </defs>
          )}
          <g fill="none" strokeWidth={thickness}>
            <circle cx={center} cy={center} r={radius} stroke={track} />
            {clamped > 0 && (
              <circle
                cx={center}
                cy={center}
                r={radius}
                stroke={fill}
                pathLength={100}
                strokeDasharray={`${clamped} 100`}
                strokeLinecap="round"
                transform={`rotate(-90 ${center} ${center})`}
              />
            )}
          </g>
        </svg>
      )}
      {children && (
        <div className="absolute inset-0 flex flex-col items-center justify-center">
          {children}
        </div>
      )}
    </ChartFrame>
  );
}
