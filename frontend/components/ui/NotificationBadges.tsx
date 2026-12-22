import { ColorBadge } from "@/components/ui/PolicyBadges.tsx";

/** Color map for notification provider/alert/receiver status. */
export const STATUS_COLORS: Record<string, string> = {
  ready: "var(--success)",
  "not ready": "var(--error)",
  suspended: "var(--warning)",
  unknown: "var(--text-secondary)",
};

export function StatusBadge({ status }: { status: string }) {
  const key = status.toLowerCase();
  const labels: Record<string, string> = {
    ready: "Ready",
    "not ready": "Not ready",
    suspended: "Suspended",
    unknown: "Unknown",
  };
  return (
    <ColorBadge
      label={labels[key] ?? status}
      color={STATUS_COLORS[key] ?? "var(--text-secondary)"}
    />
  );
}
