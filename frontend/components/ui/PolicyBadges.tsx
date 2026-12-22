import { ColorBadge } from "@/components/ui/ColorBadge.tsx";

export { ColorBadge } from "@/components/ui/ColorBadge.tsx";
export { SEVERITY_COLORS, SEVERITY_ORDER } from "@/lib/badge-colors.ts";

import { SEVERITY_COLORS } from "@/lib/badge-colors.ts";

const ENGINE_LABELS: Record<string, string> = {
  kyverno: "Kyverno",
  gatekeeper: "Gatekeeper",
};

/** Kyverno reports a result, Gatekeeper the constraint's enforcement action. */
const ACTION_LABELS: Record<string, string> = {
  fail: "Fail",
  warn: "Warn",
  error: "Error",
  deny: "Deny",
  dryrun: "Dry run",
};

const capitalize = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);

export function SeverityBadge({ severity }: { severity: string }) {
  return (
    <ColorBadge
      label={capitalize(severity)}
      color={SEVERITY_COLORS[severity] ?? "var(--text-muted)"}
    />
  );
}

export function EngineBadge({ engine }: { engine: string }) {
  return (
    <ColorBadge
      label={ENGINE_LABELS[engine] ?? engine}
      color="var(--text-muted)"
    />
  );
}

export function BlockingBadge({ blocking }: { blocking: boolean }) {
  return (
    <span
      className="whitespace-nowrap text-xs text-text-secondary"
      title={
        blocking
          ? "New resources that break this policy are rejected"
          : "Violations are reported, not blocked"
      }
    >
      {blocking ? "Enforce" : "Audit"}
    </span>
  );
}

export function ActionBadge({ action }: { action: string }) {
  return (
    <ColorBadge
      label={ACTION_LABELS[action.toLowerCase()] ?? action}
      color="var(--text-muted)"
    />
  );
}
