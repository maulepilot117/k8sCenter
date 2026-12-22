import { when } from "@/components/rubrik/RubrikNamespacePanel.tsx";
import { Button } from "@/components/ui/Button.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import ResourceTable, {
  type Column,
  type Row,
} from "@/components/ui/ResourceTable.tsx";
import { StatusDot } from "@/components/ui/StatusDot.tsx";
import {
  Ago,
  Empty,
  Muted,
  Name,
  phaseLabel,
  RUBRIK_COMPLIANCE,
  type RubrikBackupRow,
  Truncated,
} from "@/components/velero/BackupsResourceTable.tsx";
import { outcomeTone, phaseTone } from "@/components/velero/velero-utils.ts";
import { durationShort } from "@/lib/format.ts";
import type { Schedule } from "@/lib/velero-types.ts";

const SCHEDULES_COLUMNS: Column[] = [
  { key: "name", label: "Name", width: "minmax(0, 2fr)" },
  { key: "provider", label: "Provider", width: "64px" },
  { key: "status", label: "Status", width: "130px" },
  { key: "schedule", label: "Schedule", width: "minmax(0, 1.2fr)" },
  { key: "newestRun", label: "Newest run", width: "130px" },
  { key: "lastBackup", label: "Last backup", width: "88px", align: "right" },
  { key: "nextRun", label: "Next run", width: "72px", align: "right" },
  { key: "actions", label: "", width: "80px" },
];

/**
 * Names the phase of a schedule's newest backup, when it has one. That
 * backup may be a manual trigger, so it is shown apart from "Last Backup",
 * which is Velero's status.lastBackup and only moves on cron runs.
 */
function newestBackupLabel(s: Schedule): string | undefined {
  return s.lastBackupPhase
    ? `Newest backup: ${phaseLabel(s.lastBackupPhase)}`
    : undefined;
}

/**
 * When the next run is. The server computes it from now, so it is only in the
 * past on a page left open; a paused or invalid schedule has none.
 */
function NextRun({ schedule }: { schedule: Schedule }) {
  if (schedule.paused || !schedule.nextRunTime) {
    return (
      <span title={schedule.paused ? "Paused, no run is scheduled" : undefined}>
        <Muted>—</Muted>
      </span>
    );
  }
  const ms = Date.parse(schedule.nextRunTime) - Date.now();
  return (
    <span title={when(schedule.nextRunTime)}>
      <Muted>{ms > 0 ? `in ${durationShort(ms)}` : "due now"}</Muted>
    </span>
  );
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
    return <Empty>No schedules found.</Empty>;
  }

  const rows: Row[] = schedules.map((s) => ({
    id: `${s.namespace}/${s.name}`,
    cells: {
      name: <Name name={s.name} sub={s.namespace} />,
      status: (
        <StatusBadge
          label={s.paused ? "Paused" : phaseLabel(s.phase, "Not checked yet")}
          tone={phaseTone(s.paused ? "Paused" : s.phase)}
        />
      ),
      provider: <Muted>Velero</Muted>,
      schedule: (
        <Truncated text={s.schedule}>
          <span className="font-mono text-[12px] text-text-muted">
            {s.schedule}
          </span>
        </Truncated>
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
              {phaseLabel(s.lastBackupPhase)}
            </>
          ) : (
            "—"
          )}
        </span>
      ),
      lastBackup: <Ago iso={s.lastBackup} missing="Never" />,
      nextRun: <NextRun schedule={s} />,
      actions: (
        <div className="whitespace-nowrap" onClick={(e) => e.stopPropagation()}>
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
          <Name
            name={r.name}
            sub={`${r.kind}${r.relic ? " · no longer seen by RSC" : ""}`}
          />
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
        // No time also means none this user may see, so not "Never".
        lastBackup: <Ago iso={r.newestSnapshot} />,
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
