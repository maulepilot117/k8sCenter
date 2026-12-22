import { ColorBadge } from "@/components/ui/ColorBadge.tsx";
import type { DriftStatus, Status, ThresholdSource } from "@/lib/eso-types.ts";

const STATUS_COLORS: Record<Status, string> = {
  Synced: "var(--success)",
  SyncFailed: "var(--error)",
  Refreshing: "var(--accent)",
  Stale: "var(--warning)",
  Drifted: "var(--warning)",
  Unknown: "var(--text-muted)",
};

/** Display names; the API values are the keys. */
export const STATUS_LABELS: Record<Status, string> = {
  Synced: "Synced",
  SyncFailed: "Sync failed",
  Refreshing: "Refreshing",
  Stale: "Stale",
  Drifted: "Drifted",
  Unknown: "Unknown",
};

const DRIFT_COLORS: Record<DriftStatus, string> = {
  InSync: "var(--success)",
  Drifted: "var(--warning)",
  Unknown: "var(--text-muted)",
};

const DRIFT_LABELS: Record<DriftStatus, string> = {
  InSync: "In sync",
  Drifted: "Drifted",
  Unknown: "Drift unknown",
};

const SOURCE_LABELS: Record<ThresholdSource, string> = {
  default: "Default",
  externalsecret: "ExternalSecret",
  secretstore: "Store",
  clustersecretstore: "ClusterStore",
};

/** Renders a pill badge for ExternalSecret status. */
export function StatusBadge({ status }: { status: Status }) {
  return (
    <ColorBadge
      label={STATUS_LABELS[status] ?? status}
      color={STATUS_COLORS[status] ?? "var(--text-muted)"}
    />
  );
}

/**
 * Status of a SecretStore or ClusterSecretStore. The API reuses the
 * ExternalSecret status, but nothing syncs into a store: "Synced" means the
 * controller validated it.
 */
export function StoreStatusBadge({ status }: { status: Status }) {
  const label =
    status === "Synced"
      ? "Ready"
      : status === "SyncFailed"
        ? "Not ready"
        : status === "Refreshing"
          ? "Validating"
          : "Unknown";
  return (
    <ColorBadge
      label={label}
      color={STATUS_COLORS[status] ?? "var(--text-muted)"}
    />
  );
}

/** Renders a pill badge for the tri-state drift indicator. Used inline on
 * detail pages alongside the status badge. List rows rely on the Status
 * badge alone (DriftStatus = "Drifted" is overlaid into Status by
 * DeriveStatus on the detail endpoint). */
export function DriftBadge({ status }: { status: DriftStatus }) {
  return (
    <ColorBadge
      label={DRIFT_LABELS[status] ?? status}
      color={DRIFT_COLORS[status] ?? "var(--text-muted)"}
    />
  );
}

/** Threshold source attribution badge — Phase D resolver populates these per
 * key (StaleAfterMinutesSource, AlertOnRecoverySource, etc.). Phase A response
 * shape carries the field but always omits the value, so renders nothing. */
export function SourceBadge({ source }: { source?: ThresholdSource }) {
  if (!source) return null;
  return (
    <span className="inline-flex items-center px-1.5 py-0.5 rounded text-[11px] font-normal text-text-muted bg-base border border-border-subtle">
      {SOURCE_LABELS[source] ?? source}
    </span>
  );
}

/** Provider family badge (vault, aws, gcp, azurekv, kubernetes, ...).
 * Uses muted styling — provider is informational, not status-driven. */
export function ProviderBadge({ provider }: { provider: string }) {
  if (!provider) {
    return <span className="text-xs text-text-muted">&mdash;</span>;
  }
  return <ColorBadge label={provider} color="var(--text-muted)" />;
}
