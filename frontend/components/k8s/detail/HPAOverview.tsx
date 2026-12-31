import { Field, SectionHeader } from "@/components/ui/Field.tsx";
import { resourceHref } from "@/lib/k8s-links.ts";
import type {
  HorizontalPodAutoscaler,
  HPAMetricTarget,
  HPAMetricValue,
  K8sResource,
} from "@/lib/k8s-types.ts";
import { statusIndex } from "@/src/lib/first-by.ts";
import { ConditionsTable } from "./ConditionsTable.tsx";

type Metric = NonNullable<HorizontalPodAutoscaler["spec"]["metrics"]>[number];
type Current = NonNullable<
  NonNullable<HorizontalPodAutoscaler["status"]>["currentMetrics"]
>[number];
/** The one populated source of a metric, whatever its type. */
function source(m: Metric): { target: HPAMetricTarget } | undefined;
function source(m: Current): { current: HPAMetricValue } | undefined;
function source(
  m: Metric | Current,
): { target?: HPAMetricTarget; current?: HPAMetricValue } | undefined {
  return m.containerResource ?? m.resource ?? m.external ?? m.pods ?? m.object;
}

function metricName(m: Metric | Current): string {
  if (m.containerResource) {
    return `${m.containerResource.name} (${m.containerResource.container})`;
  }
  return (
    m.resource?.name ?? (m.external ?? m.pods ?? m.object)?.metric?.name ?? "-"
  );
}

function metricsByType(rows: readonly Current[]) {
  const index = new Map<string, Map<string, Current>>();
  for (const row of rows) {
    let names = index.get(row.type);
    if (!names) {
      names = new Map();
      index.set(row.type, names);
    }
    const name = metricName(row);
    if (!names.has(name)) names.set(name, row);
  }
  return index;
}

function formatValue(v: HPAMetricValue | undefined): string {
  if (!v) return "-";
  if (v.averageUtilization !== undefined) return `${v.averageUtilization}%`;
  if (v.averageValue !== undefined) return `${v.averageValue} (average)`;
  return v.value ?? "-";
}

/** Tolerance is a quantity ("50m", "0.05"); show it as a percentage. */
export function tolerancePercent(q: string | undefined): string | undefined {
  if (!q) return undefined;
  const n = q.endsWith("m") ? Number(q.slice(0, -1)) / 1000 : Number(q);
  return Number.isFinite(n) ? `${Math.round(n * 1000) / 10}%` : q;
}

export function HPAOverview({ resource }: { resource: K8sResource }) {
  const hpa = resource as HorizontalPodAutoscaler;
  const spec = hpa.spec;
  const status = hpa.status;
  const target = spec?.scaleTargetRef;
  const targetHref = target
    ? resourceHref(target.kind, hpa.metadata.namespace, target.name)
    : null;
  const min = spec?.minReplicas ?? 1;
  const scaledToZero = status?.conditions?.find(
    (c) => c.type === "ScaledToZero" && c.status === "True",
  );
  const scaleUp = tolerancePercent(spec?.behavior?.scaleUp?.tolerance);
  const scaleDown = tolerancePercent(spec?.behavior?.scaleDown?.tolerance);
  const metrics = spec?.metrics ?? [];
  const statuses = status?.currentMetrics;
  const byMetric = statusIndex(statuses, metrics.length, metricsByType);

  return (
    <div className="space-y-4">
      <div>
        <SectionHeader>Summary</SectionHeader>
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
          <Field
            label="Target"
            value={
              target ? (
                targetHref ? (
                  <a href={targetHref} className="text-brand hover:underline">
                    {target.kind}/{target.name}
                  </a>
                ) : (
                  `${target.kind}/${target.name}`
                )
              ) : (
                "-"
              )
            }
          />
          <Field
            label="Min replicas"
            value={min === 0 ? "0 (scale to zero)" : String(min)}
          />
          <Field
            label="Max replicas"
            value={String(spec?.maxReplicas ?? "-")}
          />
          <Field
            label="Current replicas"
            value={String(status?.currentReplicas ?? 0)}
          />
          <Field
            label="Desired replicas"
            value={String(status?.desiredReplicas ?? 0)}
          />
          {scaleUp && <Field label="Scale-up tolerance" value={scaleUp} />}
          {scaleDown && (
            <Field label="Scale-down tolerance" value={scaleDown} />
          )}
        </div>
        {scaledToZero && (
          <div className="mt-3">
            <span className="inline-flex items-center rounded-full px-2 py-0.5 text-xs font-medium ring-1 ring-inset bg-accent/10 text-accent ring-accent/20">
              Scaled to zero
            </span>
          </div>
        )}
      </div>

      {metrics.length > 0 && (
        <div>
          <SectionHeader>Metrics</SectionHeader>
          <div className="overflow-x-auto rounded-md border border-border-primary">
            <table className="w-full text-sm">
              <thead>
                <tr className="border-b border-border-primary">
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Type
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Metric
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Current
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Target
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border-subtle">
                {metrics.map((m) => {
                  const name = metricName(m);
                  const cur = byMetric
                    ? byMetric.get(m.type)?.get(name)
                    : statuses?.find(
                        (c) => c.type === m.type && metricName(c) === name,
                      );
                  return (
                    // The whole spec: two metrics can share type and name.
                    <tr key={JSON.stringify(m)}>
                      <td className="px-3 py-1.5 text-text-secondary">
                        {m.type}
                      </td>
                      <td className="px-3 py-1.5 font-mono text-xs text-text-secondary break-all">
                        {name}
                      </td>
                      <td className="px-3 py-1.5 text-text-secondary">
                        {formatValue(cur && source(cur)?.current)}
                      </td>
                      <td className="px-3 py-1.5 text-text-secondary">
                        {formatValue(source(m)?.target)}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {status?.conditions && <ConditionsTable conditions={status.conditions} />}
    </div>
  );
}
