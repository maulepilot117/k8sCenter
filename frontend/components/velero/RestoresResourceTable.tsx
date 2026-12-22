import StatusBadge, { type Tone } from "@/components/ui/glass/StatusBadge.tsx";
import ResourceTable, {
  type Column,
  type Row,
} from "@/components/ui/ResourceTable.tsx";
import {
  Ago,
  Empty,
  Issues,
  Muted,
  Name,
  phaseLabel,
  Truncated,
} from "@/components/velero/BackupsResourceTable.tsx";
import { phaseTone } from "@/components/velero/velero-utils.ts";
import type {
  RubrikOperation,
  RubrikOperationState,
} from "@/lib/rubrik-types.ts";
import type { Restore } from "@/lib/velero-types.ts";

/** A Rubrik restore's state, in the words of the Rubrik job status. */
const RUBRIK_STATE: Record<
  RubrikOperationState,
  { label: string; tone: Tone }
> = {
  applying: { label: "Sending", tone: "info" },
  running: { label: "Running", tone: "info" },
  succeeded: { label: "Succeeded", tone: "ok" },
  failed: { label: "Failed", tone: "crit" },
  partial: { label: "Partial", tone: "warn" },
  unknown: { label: "Outcome unknown", tone: "warn" },
};

const RESTORES_COLUMNS: Column[] = [
  { key: "name", label: "Name", width: "minmax(0, 3fr)" },
  { key: "provider", label: "Provider", width: "64px" },
  { key: "status", label: "Status", width: "130px" },
  { key: "backup", label: "Backup", width: "minmax(0, 2fr)" },
  { key: "started", label: "Started", width: "56px", align: "right" },
  { key: "items", label: "Items", width: "80px", align: "right" },
  {
    key: "issues",
    label: "Issues",
    width: "minmax(88px, 1fr)",
    align: "right",
  },
];

export function RestoresResourceTable({
  restores,
  rubrik = [],
  objectNames = {},
}: {
  restores: Restore[];
  /** Rubrik restore operations shown with the Velero restores. */
  rubrik?: RubrikOperation[];
  /** RSC object id to its name, from the Rubrik list. */
  objectNames?: Record<string, string>;
}) {
  if (restores.length === 0 && rubrik.length === 0) {
    return <Empty>No restores found.</Empty>;
  }

  const rows: Row[] = restores.map((r) => ({
    id: `${r.namespace}/${r.name}`,
    cells: {
      name: <Name name={r.name} sub={r.namespace} />,
      provider: <Muted>Velero</Muted>,
      status: (
        <StatusBadge label={phaseLabel(r.phase)} tone={phaseTone(r.phase)} />
      ),
      backup: (
        <Truncated text={r.backupName || r.scheduleName || "—"}>
          <Muted>{r.backupName || r.scheduleName || "—"}</Muted>
        </Truncated>
      ),
      started: <Ago iso={r.startTime} />,
      items: (
        <Muted>
          {r.itemsRestored}/{r.totalItems}
        </Muted>
      ),
      issues: <Issues warnings={r.warnings} errors={r.errors} />,
    },
  }));

  for (const op of rubrik) {
    const state = RUBRIK_STATE[op.state] ?? RUBRIK_STATE.unknown;
    // Why a failed, partial or unknown restore ended so.
    const issue = op.state !== "succeeded" ? op.message : undefined;
    rows.push({
      id: `rubrik/${op.id}`,
      cells: {
        name: (
          <Name
            name={objectNames[op.objectId] ?? op.namespace}
            sub={op.namespace}
          />
        ),
        provider: <Muted>Rubrik</Muted>,
        status: <StatusBadge label={state.label} tone={state.tone} />,
        backup: <Muted>Rubrik snapshot</Muted>,
        started: <Ago iso={op.createdAt} />,
        items: <Muted>—</Muted>,
        issues: issue ? (
          <span title={issue} className="line-clamp-2 text-[13px] text-warning">
            {issue}
          </span>
        ) : (
          <Muted>—</Muted>
        ),
      },
    });
  }

  return <ResourceTable columns={RESTORES_COLUMNS} rows={rows} />;
}
