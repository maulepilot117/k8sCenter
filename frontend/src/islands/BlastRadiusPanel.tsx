import StatusBadge, { type Tone } from "@/components/ui/glass/StatusBadge.tsx";
import { getResourceSection, KIND_ROUTE_MAP } from "@/lib/types/diagnostics.ts";

export interface AffectedResource {
  kind: string;
  name: string;
  health: string;
  impact: string;
}

interface BlastRadiusPanelProps {
  directlyAffected: AffectedResource[];
  potentiallyAffected: AffectedResource[];
  namespace: string;
}

const HEALTH: Record<string, { label: string; tone: Tone }> = {
  healthy: { label: "Healthy", tone: "ok" },
  degraded: { label: "Degraded", tone: "warn" },
  failing: { label: "Failing", tone: "crit" },
  unknown: { label: "Unknown", tone: "neutral" },
};

function detailHref(kind: string, name: string, namespace: string): string {
  if (kind === "HorizontalPodAutoscaler") {
    return `/scaling/hpas/${namespace}/${name}`;
  }
  const route = KIND_ROUTE_MAP[kind] ?? `${kind.toLowerCase()}s`;
  return `/${getResourceSection(kind)}/${route}/${namespace}/${name}`;
}

function ResourceRow({
  resource,
  namespace,
}: {
  resource: AffectedResource;
  namespace: string;
}) {
  const health = HEALTH[resource.health] ?? HEALTH.unknown;
  return (
    <a
      href={detailHref(resource.kind, resource.name, namespace)}
      className="flex items-center gap-3 border-b border-border-primary px-4 py-2 text-inherit no-underline"
    >
      <span className="min-w-[72px] text-[11px] text-text-muted">
        {resource.kind}
      </span>
      <span
        className="flex-1 truncate text-[13px] text-accent"
        title={resource.name}
      >
        {resource.name}
      </span>
      <StatusBadge label={health.label} tone={health.tone} />
      <span
        className="max-w-[140px] truncate text-xs text-text-muted"
        title={resource.impact}
      >
        {resource.impact}
      </span>
    </a>
  );
}

function Section({
  title,
  resources,
  namespace,
}: {
  title: string;
  resources: AffectedResource[];
  namespace: string;
}) {
  return (
    <div className="overflow-hidden rounded-lg border border-border-primary bg-surface">
      <div className="border-b border-border-primary px-4 py-2 text-xs font-medium text-text-secondary">
        {title} ({resources.length})
      </div>
      {resources.length === 0 ? (
        <div className="p-4 text-[13px] text-text-muted">
          No affected resources
        </div>
      ) : (
        resources.map((r) => (
          <ResourceRow
            key={`${r.kind}-${r.name}`}
            resource={r}
            namespace={namespace}
          />
        ))
      )}
    </div>
  );
}

export default function BlastRadiusPanel({
  directlyAffected,
  potentiallyAffected,
  namespace,
}: BlastRadiusPanelProps) {
  return (
    <div className="flex flex-col gap-3">
      <Section
        title="Directly affected"
        resources={directlyAffected}
        namespace={namespace}
      />
      <Section
        title="Potentially affected"
        resources={potentiallyAffected}
        namespace={namespace}
      />
    </div>
  );
}
