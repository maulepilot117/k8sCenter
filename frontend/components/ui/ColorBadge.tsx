import { StatusDot } from "@/components/ui/StatusDot.tsx";

const QUIET = ["var(--success)", "var(--text-muted)", "var(--text-secondary)"];

/**
 * Generic tinted badge. Only a color that asks for attention is filled: a
 * success color is a dot and plain text, a neutral one is plain text.
 */
export function ColorBadge({ label, color }: { label: string; color: string }) {
  if (QUIET.includes(color)) {
    return (
      <span className="inline-flex items-center gap-2 whitespace-nowrap text-xs">
        {color === "var(--success)" && <StatusDot status="success" size={6} />}
        <span className="text-text-secondary">{label}</span>
      </span>
    );
  }
  return (
    <span
      className="inline-flex items-center whitespace-nowrap px-2 py-0.5 rounded text-xs font-medium"
      style={{
        color,
        backgroundColor: `color-mix(in srgb, ${color} 15%, transparent)`,
      }}
    >
      {label}
    </span>
  );
}
