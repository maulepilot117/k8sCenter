import { ColorBadge } from "@/components/ui/ColorBadge.tsx";
import type { CertStatus, Issuer } from "@/lib/certmanager-types.ts";

const STATUS_COLORS: Record<CertStatus, string> = {
  Ready: "var(--success)",
  Issuing: "var(--accent)",
  Failed: "var(--error)",
  Expired: "var(--error)",
  Expiring: "var(--warning)",
  Unknown: "var(--text-muted)",
};

/** Renders a pill badge for certificate status. */
export function StatusBadge({ status }: { status: CertStatus }) {
  return (
    <ColorBadge
      label={status}
      color={STATUS_COLORS[status] ?? "var(--text-muted)"}
    />
  );
}

/** Renders a pill badge for issuer type (ACME, CA, Vault, etc.). */
export function IssuerTypeBadge({ type }: { type: Issuer["type"] }) {
  return (
    <ColorBadge
      label={type === "SelfSigned" ? "Self-signed" : type}
      color="var(--text-muted)"
    />
  );
}

/**
 * Days until expiry. The status badge beside it already says "Expiring", so
 * this is text, red only past the certificate's own critical threshold (an
 * annotation can change it).
 */
export function ExpiryBadge({
  daysRemaining,
  criticalDays,
}: {
  daysRemaining?: number;
  criticalDays?: number;
}) {
  if (daysRemaining === undefined || daysRemaining === null) {
    return <span className="text-xs text-text-muted">&mdash;</span>;
  }
  // 0 means the backend resolved no threshold, as does a missing value.
  const critical = daysRemaining <= (criticalDays || 7);
  return (
    <span
      className={`whitespace-nowrap font-mono text-xs tabular-nums ${
        critical ? "text-danger" : "text-text-secondary"
      }`}
    >
      {daysRemaining < 0 ? `${-daysRemaining}d ago` : `${daysRemaining}d left`}
    </span>
  );
}
