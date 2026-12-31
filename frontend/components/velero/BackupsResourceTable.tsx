import type { ReactNode } from "react";
import { when } from "@/components/rubrik/RubrikNamespacePanel.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { Card } from "@/components/ui/Card.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import ResourceTable, {
  type Column,
  type Row,
} from "@/components/ui/ResourceTable.tsx";
import { phaseTone } from "@/components/velero/velero-utils.ts";
import { age } from "@/lib/format.ts";
import type { RubrikInput } from "@/lib/protection-overview.ts";
import type { RubrikCompliance, RubrikObject } from "@/lib/rubrik-types.ts";
import type { Backup } from "@/lib/velero-types.ts";

/**
 * One Rubrik object on the Backups page: a namespace or a protection set,
 * with its SLA domain, compliance and newest snapshot. `panelNamespace` is
 * a namespace whose Rubrik detail lists the object, so its snapshots can be
 * opened; absent when no namespace row the user can see names it.
 */
export interface RubrikBackupRow {
  id: string;
  name: string;
  /** "Namespace", or "Protection set" with what it covers. */
  kind: string;
  sla: string;
  /** The effective SLA domain's id, to look up its frequency. */
  slaId: string;
  /** RSC's assignment type: Direct, Derived (inherited) or Unassigned. */
  assignment?: string;
  compliance: RubrikCompliance;
  newestSnapshot?: string;
  relic: boolean;
  panelNamespace?: string;
}

/** What a protection set covers, in a few words. */
function covers(o: RubrikObject): string {
  if (o.coverage.all) return "every namespace";
  if (o.coverage.unresolved) return "namespaces RSC does not resolve";
  const ns = o.coverage.namespaces ?? [];
  return ns.length > 0 ? ns.join(", ") : "no namespace";
}

/**
 * The Rubrik rows for the Backups page: every object the Rubrik answer
 * shows the user, in its order. Anything but a loaded answer has none; the
 * page explains those states on its own.
 */
export function rubrikBackupRows(input: RubrikInput): RubrikBackupRow[] {
  if (input.kind !== "loaded" || input.list.noAccess) return [];
  const { namespaces, objects } = input.list;
  const panelByObject = new Map<string, string>();
  for (const row of namespaces) {
    for (const id of row.objectIds) {
      if (!panelByObject.has(id)) panelByObject.set(id, row.namespace);
    }
  }
  return objects.map((o) => ({
    id: o.id,
    name: o.name,
    kind:
      o.family === "protectionSet"
        ? `Protection set · covers ${covers(o)}`
        : "Namespace",
    sla: o.effectiveSla?.name || "No SLA",
    slaId: o.effectiveSla?.id ?? "",
    assignment: o.slaAssignment,
    compliance: o.compliance,
    newestSnapshot: o.newestSnapshot,
    relic: !!o.relic,
    panelNamespace: panelByObject.get(o.id),
  }));
}

/** A Rubrik row's status badge: its SLA compliance. */
export const RUBRIK_COMPLIANCE: Record<
  RubrikCompliance,
  { label: string; tone: "ok" | "crit" | "neutral" }
> = {
  in_compliance: { label: "In compliance", tone: "ok" },
  out_of_compliance: { label: "Out of compliance", tone: "crit" },
  unknown: { label: "Unknown", tone: "neutral" },
};

const BACKUPS_COLUMNS: Column[] = [
  { key: "name", label: "Name", width: "minmax(0, 1fr)" },
  { key: "provider", label: "Provider", width: "64px" },
  { key: "status", label: "Status", width: "116px" },
  { key: "schedule", label: "Schedule", width: "88px" },
  { key: "started", label: "Started", width: "56px", align: "right" },
  { key: "items", label: "Items", width: "80px", align: "right" },
  { key: "issues", label: "Issues", width: "88px", align: "right" },
  { key: "actions", label: "", width: "120px" },
];

export function BackupsResourceTable({
  backups,
  deleting,
  onDelete,
  rubrik = [],
  onOpenRubrik,
}: {
  backups: Backup[];
  deleting: string | null;
  onDelete: (ns: string, name: string) => void;
  /** Rubrik objects shown with the Velero backups, a provider each. */
  rubrik?: RubrikBackupRow[];
  /** Opens the Rubrik detail of a namespace (its snapshots). */
  onOpenRubrik?: (namespace: string) => void;
}) {
  if (backups.length === 0 && rubrik.length === 0) {
    return <Empty>No backups found.</Empty>;
  }

  const rows: Row[] = backups.map((b) => ({
    id: `${b.namespace}/${b.name}`,
    cells: {
      name: <Name name={b.name} sub={b.namespace} />,
      provider: <Muted>Velero</Muted>,
      status: (
        <StatusBadge label={phaseLabel(b.phase)} tone={phaseTone(b.phase)} />
      ),
      schedule: (
        <Truncated text={b.scheduleName || "—"}>
          <Muted>{b.scheduleName || "—"}</Muted>
        </Truncated>
      ),
      started: <Ago iso={b.startTime} />,
      items: (
        <Muted>
          {b.itemsBackedUp}/{b.totalItems}
        </Muted>
      ),
      issues: <Issues warnings={b.warnings} errors={b.errors} />,
      actions: (
        <div
          className="flex gap-1 whitespace-nowrap"
          onClick={(e) => e.stopPropagation()}
        >
          <a href={`/backup/restores/new?backup=${b.name}`}>
            <Button type="button" variant="ghost" size="sm">
              Restore
            </Button>
          </a>
          <Button
            type="button"
            variant="ghost"
            size="sm"
            onClick={() => onDelete(b.namespace, b.name)}
            disabled={deleting === `backup-${b.namespace}-${b.name}`}
          >
            {deleting === `backup-${b.namespace}-${b.name}` ? "…" : "Delete"}
          </Button>
        </div>
      ),
    },
  }));

  for (const r of rubrik) {
    const badge = RUBRIK_COMPLIANCE[r.compliance] ?? RUBRIK_COMPLIANCE.unknown;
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
        schedule: <Muted>SLA {r.sla}</Muted>,
        started: <Ago iso={r.newestSnapshot} />,
        items: <Muted>—</Muted>,
        issues: <Muted>—</Muted>,
        actions:
          panel && onOpenRubrik ? (
            <div
              style={{ display: "flex", gap: "4px" }}
              onClick={(e) => e.stopPropagation()}
            >
              <Button
                type="button"
                variant="ghost"
                size="sm"
                data-rubrik-namespace={panel}
                aria-label={`Snapshots of ${r.name}`}
                onClick={() => onOpenRubrik(panel)}
              >
                Snapshots
              </Button>
            </div>
          ) : null,
      },
    });
  }

  return (
    <ResourceTable columns={BACKUPS_COLUMNS} rows={rows} chevron={false} />
  );
}

/** "PartiallyFailed" reads "Partially failed". */
export function phaseLabel(phase: string, empty = "Not started"): string {
  if (!phase) return empty;
  const words = phase.replace(/([a-z])([A-Z])/g, "$1 $2").toLowerCase();
  return words.charAt(0).toUpperCase() + words.slice(1);
}

export function Muted({ children }: { children: ReactNode }) {
  return (
    <span className="text-[13px] tabular-nums text-text-muted">{children}</span>
  );
}

export function Truncated({
  text,
  children,
}: {
  text: string;
  children: ReactNode;
}) {
  return (
    <div className="truncate" title={text}>
      {children}
    </div>
  );
}

export function Name({ name, sub }: { name: string; sub: string }) {
  return (
    <div className="min-w-0">
      <Truncated text={name}>
        <span className="font-mono text-[13px] font-medium text-text-primary">
          {name}
        </span>
      </Truncated>
      <Truncated text={sub}>
        <span className="text-[11px] text-text-muted">{sub}</span>
      </Truncated>
    </div>
  );
}

/** A compact age, with the date and time on hover. */
export function Ago({
  iso,
  missing = "—",
}: {
  iso: string | undefined;
  missing?: string;
}) {
  if (!iso) return <Muted>{missing}</Muted>;
  return (
    <span title={when(iso)}>
      <Muted>{age(iso)}</Muted>
    </span>
  );
}

export function Issues({
  warnings,
  errors,
}: {
  warnings: number;
  errors: number;
}) {
  const parts = [
    [errors, "error"],
    [warnings, "warning"],
  ]
    .filter(([n]) => Number(n) > 0)
    .map(([n, word]) => `${n} ${word}${n === 1 ? "" : "s"}`);
  if (parts.length === 0) return <Muted>0</Muted>;
  return (
    <span className="text-[13px] tabular-nums text-warning [overflow-wrap:normal]">
      {parts.join(", ")}
    </span>
  );
}

export function Empty({ children }: { children: ReactNode }) {
  return (
    <Card className="text-center">
      <p className="m-0 text-[13px] text-text-muted">{children}</p>
    </Card>
  );
}
