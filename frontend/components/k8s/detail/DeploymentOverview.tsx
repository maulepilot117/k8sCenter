import { SectionHeader } from "@/components/ui/Field.tsx";
import type { Deployment, K8sResource } from "@/lib/k8s-types.ts";
import { ConditionsGrid } from "./ConditionsGrid.tsx";
import { DetailTimestamp } from "./DetailAge.tsx";
import type { InfoGridItem } from "./InfoGrid.tsx";
import { InfoGrid } from "./InfoGrid.tsx";
import { VulnerabilityLink } from "./VulnerabilityLink.tsx";

function parseCpuMillis(val: string | undefined): number {
  if (!val || val === "-") return 0;
  if (val.endsWith("m")) return parseInt(val, 10);
  return parseFloat(val) * 1000;
}

function parseMemMi(val: string | undefined): number {
  if (!val || val === "-") return 0;
  if (val.endsWith("Mi")) return parseInt(val, 10);
  if (val.endsWith("Gi")) return parseFloat(val) * 1024;
  if (val.endsWith("Ki")) return parseFloat(val) / 1024;
  return parseInt(val, 10) / (1024 * 1024);
}

export function DeploymentOverview({ resource }: { resource: K8sResource }) {
  const dep = resource as Deployment;
  const containers = dep.spec?.template?.spec?.containers ?? [];

  // Determine status text from conditions
  const availableCondition = dep.status?.conditions?.find(
    (c) => c.type === "Available",
  );
  const statusText =
    availableCondition?.status === "True"
      ? "Available"
      : (availableCondition?.reason ?? "Unavailable");
  const statusColor =
    availableCondition?.status === "True" ? "var(--success)" : "var(--warning)";

  const items: InfoGridItem[] = [
    {
      label: "Status",
      value: (
        <span style={{ display: "flex", alignItems: "center", gap: "8px" }}>
          <span
            style={{
              width: "8px",
              height: "8px",
              borderRadius: "50%",
              background: statusColor,
            }}
          />
          {statusText}
        </span>
      ),
    },
    {
      label: "Replicas",
      value: `${dep.status?.readyReplicas ?? 0}/${
        dep.spec?.replicas ?? 0
      } ready`,
    },
    { label: "Namespace", value: dep.metadata.namespace ?? "-" },
    { label: "Strategy", value: dep.spec?.strategy?.type ?? "-" },
    {
      label: "Created",
      value: dep.metadata.creationTimestamp ? (
        <DetailTimestamp iso={dep.metadata.creationTimestamp} />
      ) : (
        "-"
      ),
    },
    {
      label: "Revision",
      value: `#${
        dep.metadata.annotations?.["deployment.kubernetes.io/revision"] ?? "-"
      }`,
    },
    {
      label: "Selector",
      value: (
        <span style={{ fontSize: "11px" }}>
          {Object.entries(dep.spec?.selector?.matchLabels ?? {})
            .map(([k, v]) => `${k}=${v}`)
            .join(", ") || "-"}
        </span>
      ),
    },
    {
      label: "Image",
      value: (
        <span style={{ fontSize: "11px" }}>{containers[0]?.image ?? "-"}</span>
      ),
    },
  ];

  return (
    <div>
      <InfoGrid items={items} />

      <VulnerabilityLink
        namespace={dep.metadata.namespace}
        kind="Deployment"
        name={dep.metadata.name}
      />

      {dep.status?.conditions && (
        <ConditionsGrid conditions={dep.status.conditions} />
      )}

      {containers.length > 0 && (
        <div style={{ marginBottom: "20px" }}>
          <SectionHeader>Containers</SectionHeader>
          {containers.map((c) => {
            const ports = (
              c as {
                ports?: { containerPort?: number; protocol?: string }[];
              }
            ).ports;
            const portsStr =
              ports && ports.length > 0
                ? ports
                    .map(
                      (p) => `${p.containerPort ?? "?"}/${p.protocol ?? "TCP"}`,
                    )
                    .join(", ")
                : "-";
            const cpuReq = c.resources?.requests?.cpu ?? "-";
            const cpuLim = c.resources?.limits?.cpu ?? "-";
            const memReq = c.resources?.requests?.memory ?? "-";
            const memLim = c.resources?.limits?.memory ?? "-";

            const hasCpuBoth =
              c.resources?.requests?.cpu && c.resources?.limits?.cpu;
            const hasMemBoth =
              c.resources?.requests?.memory && c.resources?.limits?.memory;
            const showBars = hasCpuBoth || hasMemBoth;

            const cpuReqMillis = parseCpuMillis(c.resources?.requests?.cpu);
            const cpuLimMillis = parseCpuMillis(c.resources?.limits?.cpu);
            const cpuPercent =
              cpuLimMillis > 0
                ? Math.min(100, (cpuReqMillis / cpuLimMillis) * 100)
                : 0;

            const memReqMi = parseMemMi(c.resources?.requests?.memory);
            const memLimMi = parseMemMi(c.resources?.limits?.memory);
            const memPercent =
              memLimMi > 0 ? Math.min(100, (memReqMi / memLimMi) * 100) : 0;

            return (
              <div
                key={c.name}
                style={{
                  background: "var(--bg-surface)",
                  border: "1px solid var(--border-primary)",
                  borderRadius: "var(--radius)",
                  padding: "16px",
                  marginBottom: "8px",
                }}
              >
                {/* Header */}
                <div style={{ marginBottom: "12px" }}>
                  <span
                    style={{
                      fontFamily: "var(--font-mono)",
                      fontSize: "13px",
                      fontWeight: 500,
                      color: "var(--accent)",
                    }}
                  >
                    {c.name}
                  </span>
                </div>
                {/* 2x2 details */}
                <div
                  style={{
                    display: "grid",
                    gridTemplateColumns: "repeat(2, 1fr)",
                    gap: "8px",
                  }}
                >
                  <ContainerDetail label="Image" value={c.image} />
                  <ContainerDetail label="Ports" value={portsStr} />
                  <ContainerDetail
                    label="CPU request / limit"
                    value={`${cpuReq} / ${cpuLim}`}
                  />
                  <ContainerDetail
                    label="Memory request / limit"
                    value={`${memReq} / ${memLim}`}
                  />
                </div>
                {/* Usage bars */}
                {showBars && (
                  <div
                    style={{
                      display: "grid",
                      gridTemplateColumns: "1fr 1fr",
                      gap: "12px",
                      marginTop: "12px",
                    }}
                  >
                    {hasCpuBoth && (
                      <div>
                        <div
                          style={{
                            display: "flex",
                            justifyContent: "space-between",
                            fontSize: "11px",
                            marginBottom: "4px",
                          }}
                        >
                          <span style={{ color: "var(--text-muted)" }}>
                            CPU request, share of limit
                          </span>
                          <span
                            style={{
                              fontFamily: "var(--font-mono)",
                              color: "var(--text-secondary)",
                            }}
                          >
                            {Math.round(cpuPercent)}%
                          </span>
                        </div>
                        <div
                          style={{
                            height: "4px",
                            background: "var(--border-primary)",
                            borderRadius: "2px",
                            overflow: "hidden",
                          }}
                        >
                          <div
                            style={{
                              height: "100%",
                              borderRadius: "2px",
                              width: `${cpuPercent}%`,
                              background: "var(--accent)",
                            }}
                          />
                        </div>
                      </div>
                    )}
                    {hasMemBoth && (
                      <div>
                        <div
                          style={{
                            display: "flex",
                            justifyContent: "space-between",
                            fontSize: "11px",
                            marginBottom: "4px",
                          }}
                        >
                          <span style={{ color: "var(--text-muted)" }}>
                            Memory request, share of limit
                          </span>
                          <span
                            style={{
                              fontFamily: "var(--font-mono)",
                              color: "var(--text-secondary)",
                            }}
                          >
                            {Math.round(memPercent)}%
                          </span>
                        </div>
                        <div
                          style={{
                            height: "4px",
                            background: "var(--border-primary)",
                            borderRadius: "2px",
                            overflow: "hidden",
                          }}
                        >
                          <div
                            style={{
                              height: "100%",
                              borderRadius: "2px",
                              width: `${memPercent}%`,
                              background: "var(--accent)",
                            }}
                          />
                        </div>
                      </div>
                    )}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

function ContainerDetail({ label, value }: { label: string; value: string }) {
  return (
    <div style={{ display: "flex", flexDirection: "column", gap: "2px" }}>
      <span
        style={{
          fontSize: "12px",
          color: "var(--text-muted)",
        }}
      >
        {label}
      </span>
      <span
        style={{
          fontSize: "12px",
          fontFamily: "var(--font-mono)",
          color: "var(--text-secondary)",
        }}
      >
        {value}
      </span>
    </div>
  );
}
