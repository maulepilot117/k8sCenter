import type { ReactNode } from "react";
import { Button } from "@/components/ui/Button.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import ResourceTable, {
  type Column,
  type Row,
} from "@/components/ui/ResourceTable.tsx";
import { StatusDot } from "@/components/ui/StatusDot.tsx";
import {
  RUBRIK_COMPLIANCE,
  type RubrikBackupRow,
} from "@/components/velero/BackupsResourceTable.tsx";
import { outcomeTone, phaseTone } from "@/components/velero/velero-utils.ts";
import { age } from "@/lib/format.ts";
import type { Schedule } from "@/lib/velero-types.ts";

const SCHEDULES_COLUMNS: Column[] = [
  { key: "name", label: "Name", width: "2fr" },
  { key: "provider", label: "Provider", width: "90px" },
  { key: "status", label: "Status", width: "120px" },
  { key: "schedule", label: "Schedule", width: "160px" },
  { key: "newestRun", label: "Newest Run", width: "150px" },
  { key: "lastBackup", label: "Last Backup", width: "100px", align: "right" },
  { key: "nextRun", label: "Next Run", width: "100px", align: "right" },
  { key: "actions", label: "", width: "80px" },
];

/**
 * Names the phase of a schedule's newest backup, when it has one. That
 * backup may be a manual trigger, so it is shown apart from "Last Backup",
 * which is Velero's status.lastBackup and only moves on cron runs.
 */
function newestBackupLabel(s: Schedule): string | undefined {
  return s.lastBackupPhase ? `Newest backup: ${s.lastBackupPhase}` : undefined;
}

/**
 * How often an SLA domain takes a snapshot, from its most frequent schedule
 * in nanoseconds. Undefined when RSC did not say (0) or the domains were not
 * read.
 */
export function slaFrequencyText(ns: number | undefined): string | undefined {
  if (!ns || ns <= 0) return undefined;
  const minutes = Math.round(ns / 60e9);
  if (minutes < 60) return `every ${minutes} min`;
  const hours = Math.round(minutes / 60);
  if (hours < 48) return `every ${hours} h`;
  return `every ${Math.round(hours / 24)} days`;
}

export function SchedulesResourceTable({
  schedules,
  deleting,
  onDelete,
  rubrik = [],
  slaFrequency = {},
  onOpenRubrik,
}: {
  schedules: Schedule[];
  deleting: string | null;
  onDelete: (ns: string, name: string) => void;
  /** Rubrik objects, each with the SLA domain that schedules it. */
  rubrik?: RubrikBackupRow[];
  /** SLA domain id to its snapshot frequency in nanoseconds. */
  slaFrequency?: Record<string, number>;
  /** Opens the Rubrik detail of a namespace (Change SLA, snapshots). */
  onOpenRubrik?: (namespace: string) => void;
}) {
  if (schedules.length === 0 && rubrik.length === 0) {
    return (
      <div
        style={{
          textAlign: "center",
          padding: "48px 0",
          color: "var(--text-muted)",
          fontSize: "13px",
        }}
      >
        No schedules found.
      </div>
    );
  }

  const rows: Row[] = schedules.map((s) => ({
    id: `${s.namespace}/${s.name}`,
    cells: {
      name: (
        <div style={{ display: "flex", alignItems: "center", gap: "8px" }}>
          <StatusDot status={phaseTone(s.paused ? "Paused" : s.phase)} />
          <div>
            <div
              style={{
                fontSize: "13px",
                fontWeight: 500,
                color: "var(--text-primary)",
                fontFamily: "var(--font-mono, monospace)",
              }}
            >
              {s.name}
            </div>
            <div style={{ fontSize: "11px", color: "var(--text-muted)" }}>
              {s.namespace}
            </div>
          </div>
        </div>
      ),
      status: (
        <StatusBadge
          label={s.paused ? "Paused" : s.phase}
          tone={phaseTone(s.paused ? "Paused" : s.phase)}
        />
      ),
      provider: <Muted>Velero</Muted>,
      schedule: (
        <span
          style={{
            fontSize: "12px",
            fontFamily: "var(--font-mono, monospace)",
            color: "var(--text-muted)",
          }}
        >
          {s.schedule}
        </span>
      ),
      newestRun: (
        <span
          title={newestBackupLabel(s)}
          style={{
            display: "inline-flex",
            alignItems: "center",
            gap: "6px",
            fontSize: "13px",
            color: "var(--text-muted)",
          }}
        >
          {s.lastBackupPhase ? (
            <>
              <StatusDot status={outcomeTone(s.lastBackupOutcome)} size={6} />
              <span className="sr-only">Newest backup:</span>
              {s.lastBackupPhase}
            </>
          ) : (
            "—"
          )}
        </span>
      ),
      lastBackup: (
        <span
          style={{
            fontSize: "13px",
            color: "var(--text-muted)",
            fontVariantNumeric: "tabular-nums",
          }}
        >
          {s.lastBackup ? age(s.lastBackup) : "Never"}
        </span>
      ),
      nextRun: (
        <span
          style={{
            fontSize: "13px",
            color: "var(--text-muted)",
            fontVariantNumeric: "tabular-nums",
          }}
        >
          {s.nextRunTime ? age(s.nextRunTime) : "—"}
        </span>
      ),
      actions: (
        <div onClick={(e) => e.stopPropagation()}>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => onDelete(s.namespace, s.name)}
            disabled={deleting === `schedule-${s.namespace}-${s.name}`}
          >
            {deleting === `schedule-${s.namespace}-${s.name}` ? "…" : "Delete"}
          </Button>
        </div>
      ),
    },
  }));

  for (const r of rubrik) {
    const badge = RUBRIK_COMPLIANCE[r.compliance] ?? RUBRIK_COMPLIANCE.unknown;
    const frequency = slaFrequencyText(slaFrequency[r.slaId]);
    const inherited = r.assignment === "Derived";
    const panel = r.panelNamespace;
    rows.push({
      id: `rubrik/${r.id}`,
      cells: {
        name: (
          <div>
            <div
              style={{
                fontSize: "13px",
                fontWeight: 500,
                color: "var(--text-primary)",
                fontFamily: "var(--font-mono, monospace)",
              }}
            >
              {r.name}
            </div>
            <div style={{ fontSize: "11px", color: "var(--text-muted)" }}>
              {r.kind}
              {r.relic ? " · no longer seen by RSC" : ""}
            </div>
          </div>
        ),
        provider: <Muted>Rubrik</Muted>,
        status: <StatusBadge label={badge.label} tone={badge.tone} />,
        schedule: (
          <div>
            <Muted>SLA {r.sla}</Muted>
            {(frequency || inherited) && (
              <div style={{ fontSize: "11px", color: "var(--text-muted)" }}>
                {[frequency, inherited ? "inherited" : undefined]
                  .filter(Boolean)
                  .join(" · ")}
              </div>
            )}
          </div>
        ),
        newestRun: <Muted>—</Muted>,
        lastBackup: (
          <Muted>{r.newestSnapshot ? age(r.newestSnapshot) : "Never"}</Muted>
        ),
        nextRun: <Muted>—</Muted>,
        actions:
          panel && onOpenRubrik ? (
            <div onClick={(e) => e.stopPropagation()}>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                data-rubrik-namespace={panel}
                aria-label={`Rubrik details of ${r.name}`}
                onClick={() => onOpenRubrik(panel)}
              >
                Details
              </Button>
            </div>
          ) : null,
      },
    });
  }

  return (
    <ResourceTable columns={SCHEDULES_COLUMNS} rows={rows} chevron={false} />
  );
}

function Muted({ children }: { children: ReactNode }) {
  return (
    <span
      style={{
        fontSize: "13px",
        color: "var(--text-muted)",
        fontVariantNumeric: "tabular-nums",
      }}
    >
      {children}
    </span>
  );
}
