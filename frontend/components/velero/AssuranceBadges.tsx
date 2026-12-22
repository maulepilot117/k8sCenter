/** Backup assurance — shared chips and time display (Release F U36).
 *
 * Small presentational primitives the BackupAssurance island and its panels
 * share. Theme colours come from the token utilities only.
 */

import type {
  AssuranceCondition,
  SurfaceState,
} from "@/lib/backup-assurance-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";

/** A relative time with the exact one as a tooltip. */
export function When({ iso }: { iso: string }) {
  return (
    <time dateTime={iso} title={iso}>
      {timeAgo(iso)}
    </time>
  );
}

export const CONDITION_CLASS: Record<AssuranceCondition, string> = {
  overdue: "bg-warning-dim text-warning",
  failed: "bg-error-dim text-error",
  partially_failed: "bg-warning-dim text-warning",
  paused: "bg-elevated text-text-secondary",
  never_run: "bg-warning-dim text-warning",
  location_unavailable: "bg-error-dim text-error",
  collection_unknown: "bg-elevated text-text-muted",
};

export const STATE_CLASS: Record<SurfaceState, string> = {
  ok: "bg-elevated text-text-secondary",
  stale: "bg-warning-dim text-warning",
  empty: "bg-elevated text-text-secondary",
  unknown: "bg-elevated text-text-muted",
  forbidden: "bg-error-dim text-error",
  unavailable: "bg-elevated text-text-muted",
};

export function Chip({
  className: cls,
  children,
  testId,
}: {
  className: string;
  children: string;
  testId?: string;
}) {
  return (
    <span
      className={`inline-flex items-center rounded-full px-2 py-0.5 text-xs font-medium ${cls}`}
      data-testid={testId}
    >
      {children}
    </span>
  );
}
