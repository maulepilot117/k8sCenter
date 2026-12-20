import { useEffect, useState } from "react";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { StatusDot } from "@/components/ui/StatusDot.tsx";
import { ApiError, apiGet } from "@/lib/api.ts";
import {
  type HelmReleaseDetail as Detail,
  helmStatusTone,
} from "@/lib/helm-types.ts";
import { resourceHref } from "@/lib/k8s-links.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

const HISTORY_COLUMNS: Column[] = [
  { key: "revision", label: "Revision", width: "80px", align: "right" },
  { key: "status", label: "Status", width: "150px" },
  { key: "chartVersion", label: "Chart Version", width: "120px" },
  { key: "appVersion", label: "App Version", width: "120px" },
  { key: "updated", label: "Updated", width: "100px" },
  { key: "description", label: "Description" },
];

const RESOURCE_COLUMNS: Column[] = [
  { key: "kind", label: "Kind", width: "200px" },
  { key: "namespace", label: "Namespace", width: "180px" },
  { key: "name", label: "Name" },
];

function Status({ status }: { status: string }) {
  return (
    <span className="inline-flex items-center gap-2">
      <StatusDot status={helmStatusTone(status)} size={8} />
      {status}
    </span>
  );
}

function Field({ label, value }: { label: string; value: string | number }) {
  return (
    <div>
      <dt className="text-xs text-text-muted">{label}</dt>
      <dd className="font-mono text-text-primary">{value}</dd>
    </div>
  );
}

export default function HelmReleaseDetail({
  namespace,
  name,
}: {
  namespace: string;
  name: string;
}) {
  const isClient = useIsClient();
  const [release, setRelease] = useState<Detail | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!isClient) return;
    apiGet<Detail>(
      `/v1/helm/releases/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`,
    )
      .then((res) => setRelease(res.data))
      .catch((err) => {
        if (err instanceof ApiError && err.status === 404) {
          setError("Helm release not found.");
        } else {
          setError(
            err instanceof Error
              ? err.message
              : "Failed to load the Helm release",
          );
        }
      });
  }, [isClient, namespace, name]);

  if (!isClient) return null;

  return (
    <div className="p-6">
      <a href="/helm" className="text-sm text-brand hover:underline">
        &larr; Helm releases
      </a>

      {error && (
        <p className="text-sm py-4" style={{ color: "var(--error)" }}>
          {error}
        </p>
      )}

      {!error && !release && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {release && (
        <>
          <div className="flex items-center gap-3 mt-2 mb-1">
            <h1 className="text-2xl font-bold text-text-primary font-mono">
              {release.name}
            </h1>
            <Status status={release.status} />
          </div>
          <p className="text-sm text-text-muted mb-6">{release.namespace}</p>

          <dl className="grid grid-cols-2 sm:grid-cols-3 gap-x-6 gap-y-3 text-sm mb-8">
            <Field
              label="Chart"
              value={
                release.chart ? `${release.chart} ${release.chartVersion}` : "—"
              }
            />
            <Field label="App version" value={release.appVersion || "—"} />
            <Field label="Revision" value={release.revision} />
            <Field label="Last updated" value={timeAgo(release.updated)} />
            <Field
              label="First deployed"
              value={
                release.firstDeployed ? timeAgo(release.firstDeployed) : "—"
              }
            />
            <Field
              label="Apply method"
              value={
                release.applyMethod === "ssa"
                  ? "Server-side apply"
                  : release.applyMethod === "csa"
                    ? "Client-side apply"
                    : "—"
              }
            />
          </dl>

          <h2 className="text-lg font-semibold text-text-primary mb-3">
            History
          </h2>
          <div className="mb-8">
            <ResourceTable
              columns={HISTORY_COLUMNS}
              rows={release.history.map((h) => ({
                id: String(h.revision),
                cells: {
                  revision: h.revision,
                  status: <Status status={h.status} />,
                  chartVersion: (
                    <span className="font-mono">{h.chartVersion}</span>
                  ),
                  appVersion: <span className="font-mono">{h.appVersion}</span>,
                  updated: timeAgo(h.updated),
                  description: (
                    <span className="text-text-secondary">{h.description}</span>
                  ),
                },
              }))}
            />
          </div>

          <h2 className="text-lg font-semibold text-text-primary mb-3">
            Resources
          </h2>
          {release.resourcesError ? (
            <p className="text-sm text-text-muted">{release.resourcesError}</p>
          ) : release.resources.length === 0 ? (
            <p className="text-sm text-text-muted">
              This release created no resources.
            </p>
          ) : (
            <ResourceTable
              columns={RESOURCE_COLUMNS}
              rows={release.resources.map((r, i) => {
                const href = resourceHref(r.kind, r.namespace, r.name);
                return {
                  id: `${i}-${r.kind}/${r.namespace ?? ""}/${r.name}`,
                  cells: {
                    kind: r.kind,
                    namespace: r.namespace ?? "",
                    name: href ? (
                      <a
                        href={href}
                        className="font-mono text-brand hover:underline"
                      >
                        {r.name}
                      </a>
                    ) : (
                      <span className="font-mono">{r.name}</span>
                    ),
                  },
                };
              })}
            />
          )}
        </>
      )}
    </div>
  );
}
