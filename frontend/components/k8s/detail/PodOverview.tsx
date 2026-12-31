import { Field, SectionHeader } from "@/components/ui/Field.tsx";
import type { K8sResource, Pod } from "@/lib/k8s-types.ts";
import { statusColor } from "@/lib/status-colors.ts";
import { firstBy, statusIndex } from "@/src/lib/first-by.ts";
import { ConditionsTable } from "./ConditionsTable.tsx";
import { ContainerResourcesTable } from "./ContainerResourcesTable.tsx";
import { VulnerabilityLink } from "./VulnerabilityLink.tsx";

function containerStateLabel(state: Record<string, unknown>): string {
  if (state.running) return "Running";
  if (state.waiting) {
    const w = state.waiting as Record<string, unknown>;
    return w.reason ? `Waiting: ${w.reason}` : "Waiting";
  }
  if (state.terminated) {
    const t = state.terminated as Record<string, unknown>;
    return t.reason ? `Terminated: ${t.reason}` : "Terminated";
  }
  return "Unknown";
}

function containerStateVariant(state: Record<string, unknown>): string {
  if (state.running) return "running";
  if (state.waiting) return "waiting";
  if (state.terminated) {
    const t = state.terminated as Record<string, unknown>;
    return (t.exitCode as number) === 0 ? "succeeded" : "failed";
  }
  return "unknown";
}

export function PodOverview({ resource }: { resource: K8sResource }) {
  const p = resource as Pod;
  const spec = p.spec;
  const status = p.status;
  const statuses = status?.containerStatuses;
  const byName = statusIndex(statuses, spec.containers?.length ?? 0, (rows) =>
    firstBy(rows, (s) => s.name),
  );
  const imageVolumes = (spec.volumes ?? []).filter((v) => v.image);
  const deviceHealth = (statuses ?? []).flatMap((cs) =>
    (cs.allocatedResourcesStatus ?? []).flatMap((rs) =>
      (rs.resources ?? []).map((r) => ({
        container: cs.name,
        name: rs.name,
        ...r,
      })),
    ),
  );

  return (
    <div className="space-y-4">
      <VulnerabilityLink
        namespace={p.metadata.namespace}
        kind="Pod"
        name={p.metadata.name}
      />

      {/* Summary */}
      <div>
        <SectionHeader>Summary</SectionHeader>
        <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 lg:grid-cols-3">
          <div>
            <dt className="text-xs font-medium text-text-muted">Phase</dt>
            <dd className="mt-0.5">
              <span
                className={`inline-flex items-center rounded-full px-2 py-0.5 text-xs font-medium ring-1 ring-inset ${statusColor(
                  status?.phase,
                )}`}
              >
                {status?.phase}
              </span>
            </dd>
          </div>
          <Field label="Node" value={spec.nodeName ?? "-"} />
          <Field
            label="Restart policy"
            value={spec.restartPolicy ?? "Always"}
          />
          {spec.hostUsers !== undefined && (
            <Field
              label="User namespace"
              value={spec.hostUsers ? "Host" : "Isolated (own user namespace)"}
            />
          )}
          {spec.hostnameOverride && (
            <Field
              label="Hostname override"
              value={spec.hostnameOverride}
              mono
            />
          )}
        </div>
      </div>

      {/* Container Statuses */}
      {(status?.containerStatuses ?? spec.containers) && (
        <div>
          <SectionHeader>Containers</SectionHeader>
          <div className="overflow-x-auto rounded-md border border-border-primary">
            <table className="w-full text-sm">
              <thead>
                <tr className="border-b border-border-primary">
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Name
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Image
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    State
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Ready
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Restarts
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border-subtle">
                {spec.containers.map((c) => {
                  const cs = byName
                    ? byName.get(c.name)
                    : statuses?.find((s) => s.name === c.name);
                  const stateLabel = cs ? containerStateLabel(cs.state) : "-";
                  const stateVar = cs
                    ? containerStateVariant(cs.state)
                    : "unknown";
                  return (
                    <tr key={c.name}>
                      <td className="px-3 py-1.5 font-medium text-text-secondary">
                        {c.name}
                      </td>
                      <td className="px-3 py-1.5 font-mono text-xs text-text-secondary break-all">
                        {c.image}
                      </td>
                      <td className="px-3 py-1.5">
                        <span
                          className={`inline-flex items-center rounded-full px-2 py-0.5 text-xs font-medium ring-1 ring-inset ${statusColor(
                            stateVar,
                          )}`}
                        >
                          {stateLabel}
                        </span>
                      </td>
                      <td className="px-3 py-1.5 text-text-secondary">
                        {cs ? (cs.ready ? "Yes" : "No") : "-"}
                      </td>
                      <td className="px-3 py-1.5 text-text-secondary">
                        {cs?.restartCount ?? 0}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {/* Image Volumes */}
      {imageVolumes.length > 0 && (
        <div>
          <SectionHeader>Image volumes</SectionHeader>
          <div className="overflow-x-auto rounded-md border border-border-primary">
            <table className="w-full text-sm">
              <thead>
                <tr className="border-b border-border-primary">
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Volume
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Image
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Pull policy
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border-subtle">
                {imageVolumes.map((v) => (
                  <tr key={v.name}>
                    <td className="px-3 py-1.5 font-medium text-text-secondary">
                      {v.name}
                    </td>
                    <td className="px-3 py-1.5 font-mono text-xs text-text-secondary break-all">
                      {v.image?.reference ?? "-"}
                    </td>
                    <td className="px-3 py-1.5 text-text-secondary">
                      {v.image?.pullPolicy ?? "-"}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {/* Device Health */}
      {deviceHealth.length > 0 && (
        <div>
          <SectionHeader>Device health</SectionHeader>
          <div className="overflow-x-auto rounded-md border border-border-primary">
            <table className="w-full text-sm">
              <thead>
                <tr className="border-b border-border-primary">
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Container
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Resource
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Device
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Health
                  </th>
                  <th className="px-3 py-1.5 text-left text-xs font-medium text-text-muted">
                    Message
                  </th>
                </tr>
              </thead>
              <tbody className="divide-y divide-border-subtle">
                {deviceHealth.map((d) => {
                  const health = d.health ?? "Unknown";
                  return (
                    <tr key={`${d.container}-${d.name}-${d.resourceID}`}>
                      <td className="px-3 py-1.5 font-medium text-text-secondary">
                        {d.container}
                      </td>
                      <td className="px-3 py-1.5 font-mono text-xs text-text-secondary">
                        {d.name}
                      </td>
                      <td className="px-3 py-1.5 font-mono text-xs text-text-secondary break-all">
                        {d.resourceID}
                      </td>
                      <td className="px-3 py-1.5">
                        <span
                          className={`inline-flex items-center rounded-full px-2 py-0.5 text-xs font-medium ring-1 ring-inset ${statusColor(
                            health === "Unhealthy" ? "failed" : health,
                          )}`}
                        >
                          {health}
                        </span>
                      </td>
                      <td className="px-3 py-1.5 text-text-secondary">
                        {d.message ?? "-"}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {/* Resource requests and limits */}
      <ContainerResourcesTable containers={spec.containers ?? []} />

      {/* Conditions */}
      {status?.conditions && <ConditionsTable conditions={status.conditions} />}
    </div>
  );
}
