import { StatusDot, type StatusValue } from "@/components/ui/StatusDot.tsx";

export type Tone = "ok" | "warn" | "crit" | "info" | "neutral";

/** Canonical StatusValue aliases map to their Tone equivalents. */
const CANONICAL_TO_TONE: Partial<Record<StatusValue, Tone>> = {
  success: "ok",
  warning: "warn",
  error: "crit",
};

const MAP: Record<Tone, { color: string; bg: string }> = {
  ok: {
    color: "var(--success)",
    bg: "color-mix(in srgb, var(--success) 14%, transparent)",
  },
  warn: {
    color: "var(--warning)",
    bg: "color-mix(in srgb, var(--warning) 14%, transparent)",
  },
  crit: {
    color: "var(--error)",
    bg: "color-mix(in srgb, var(--error) 14%, transparent)",
  },
  info: {
    color: "var(--info)",
    bg: "color-mix(in srgb, var(--info) 14%, transparent)",
  },
  neutral: { color: "var(--text-muted)", bg: "var(--bg-elevated)" },
};

/**
 * Resource status (Available / Degraded / Failed / …). Healthy and neutral
 * states are a dot and plain text, so only a state that needs attention is
 * filled.
 */
export default function StatusBadge({
  label,
  tone = "neutral",
}: {
  label: string;
  tone?: Tone | StatusValue;
}) {
  const resolved: Tone =
    CANONICAL_TO_TONE[tone as StatusValue] ?? (tone as Tone);
  const t = MAP[resolved];
  if (resolved === "ok" || resolved === "neutral") {
    return (
      <span
        style={{
          display: "inline-flex",
          alignItems: "center",
          gap: "8px",
          fontSize: "12px",
          whiteSpace: "nowrap",
        }}
      >
        <StatusDot
          status={resolved === "ok" ? "success" : "neutral"}
          size={6}
        />
        <span style={{ color: "var(--text-secondary)" }}>{label}</span>
      </span>
    );
  }
  return (
    <span
      style={{
        fontSize: "11px",
        fontWeight: 500,
        padding: "4px 8px",
        borderRadius: "6px",
        color: t.color,
        background: t.bg,
        whiteSpace: "nowrap",
      }}
    >
      {label}
    </span>
  );
}
