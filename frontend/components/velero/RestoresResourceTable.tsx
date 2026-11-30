import type { ReactNode } from "react";
import StatusBadge, { type Tone } from "@/components/ui/glass/StatusBadge.tsx";
import ResourceTable, {
  type Column,
  type Row,
} from "@/components/ui/ResourceTable.tsx";
import { StatusDot } from "@/components/ui/StatusDot.tsx";
import { phaseTone } from "@/components/velero/velero-utils.ts";
import { age } from "@/lib/format.ts";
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
  { key: "name", label: "Name", width: "2fr" },
  { key: "provider", label: "Provider", width: "90px" },
  { key: "status", label: "Status", width: "120px" },
  { key: "backup", label: "Backup", width: "1fr" },
  { key: "started", label: "Started", width: "80px", align: "right" },
  { key: "items", label: "Items", width: "80px", align: "right" },
  { key: "issues", label: "Issues", width: "80px", align: "right" },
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
    return (
      <div
        style={{
          textAlign: "center",
          padding: "48px 0",
          color: "var(--text-muted)",
          fontSize: "13px",
        }}
      >
        No restores found.
      </div>
    );
  }

  const rows: Row[] = restores.map((r) => ({
    id: `${r.namespace}/${r.name}`,
    cells: {
      name: (
        <div style={{ display: "flex", alignItems: "center", gap: "8px" }}>
          <StatusDot status={phaseTone(r.phase)} />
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
              {r.namespace}
            </div>
          </div>
        </div>
      ),
      provider: <Muted>Velero</Muted>,
      status: <StatusBadge label={r.phase} tone={phaseTone(r.phase)} />,
      backup: (
        <span style={{ fontSize: "13px", color: "var(--text-muted)" }}>
          {r.backupName || r.scheduleName || "—"}
        </span>
      ),
      started: (
        <span
          style={{
            fontSize: "13px",
            color: "var(--text-muted)",
            fontVariantNumeric: "tabular-nums",
          }}
        >
          {r.startTime ? age(r.startTime) : "—"}
        </span>
      ),
      items: (
        <span
          style={{
            fontSize: "13px",
            color: "var(--text-muted)",
            fontVariantNumeric: "tabular-nums",
          }}
        >
          {r.itemsRestored}/{r.totalItems}
        </span>
      ),
      issues:
        r.warnings > 0 || r.errors > 0 ? (
          <span
            style={{
              fontSize: "13px",
              color: "var(--warning)",
              fontVariantNumeric: "tabular-nums",
            }}
          >
            {r.warnings}W/{r.errors}E
          </span>
        ) : (
          <span style={{ fontSize: "13px", color: "var(--success)" }}>0</span>
        ),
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
          <div>
            <div
              style={{
                fontSize: "13px",
                fontWeight: 500,
                color: "var(--text-primary)",
                fontFamily: "var(--font-mono, monospace)",
              }}
            >
              {objectNames[op.objectId] ?? op.namespace}
            </div>
            <div style={{ fontSize: "11px", color: "var(--text-muted)" }}>
              {op.namespace}
            </div>
          </div>
        ),
        provider: <Muted>Rubrik</Muted>,
        status: <StatusBadge label={state.label} tone={state.tone} />,
        backup: <Muted>Rubrik snapshot</Muted>,
        started: <Muted>{age(op.createdAt)}</Muted>,
        items: <Muted>—</Muted>,
        issues: issue ? (
          <span
            title={issue}
            style={{ fontSize: "13px", color: "var(--warning)" }}
          >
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
