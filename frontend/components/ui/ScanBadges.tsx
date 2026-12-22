import { ColorBadge } from "@/components/ui/ColorBadge.tsx";

export { SEVERITY_COLORS } from "@/lib/badge-colors.ts";

import { SEVERITY_COLORS } from "@/lib/badge-colors.ts";

/** Badge for a CVE severity with consistent coloring and text labels. */
export function CVESeverityBadge({ severity }: { severity: string }) {
  const key = severity.toLowerCase();
  const color = SEVERITY_COLORS[key] ?? "var(--text-muted)";
  const label =
    severity.charAt(0).toUpperCase() + severity.slice(1).toLowerCase();
  return <ColorBadge label={label} color={color} />;
}

/** Indicator shown when a CVE's fixedVersion is non-empty. */
export function FixAvailableBadge({ fixedVersion }: { fixedVersion: string }) {
  if (!fixedVersion) {
    return <span className="text-text-muted">&mdash;</span>;
  }
  return (
    <span
      className="font-mono text-xs text-text-primary"
      title="Upgrade available"
    >
      {fixedVersion}
    </span>
  );
}

export function ScannerBadge({ scanner }: { scanner: string }) {
  const labels: Record<string, string> = {
    trivy: "Trivy",
    kubescape: "Kubescape",
    both: "Multi-scanner",
    "": "Unknown",
  };
  return (
    <ColorBadge label={labels[scanner] ?? scanner} color="var(--text-muted)" />
  );
}

export function SeverityCount({
  label,
  count,
  color,
}: {
  label: string;
  count: number;
  color: string;
}) {
  if (count === 0) return null;
  return (
    <span
      className="inline-flex items-center gap-1 px-2 py-0.5 rounded text-xs font-medium"
      style={{
        color,
        backgroundColor: `color-mix(in srgb, ${color} 15%, transparent)`,
      }}
    >
      <span className="font-medium tabular-nums">{count}</span>
      {label}
    </span>
  );
}
