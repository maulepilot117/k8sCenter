import { useEffect, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { Field } from "@/components/ui/Field.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { ApiError, apiDelete, apiGet } from "@/lib/api.ts";
import { type ClusterTarget, currentTarget } from "@/lib/cluster.ts";
import {
  type HelmReleaseDetail as Detail,
  type HelmManagedBy,
  type HelmRepositoryOption,
  type HelmSourceInfo,
  type HelmTracking,
  helmErrorMessage,
  helmSourceLabel,
  helmStatusExplanation,
} from "@/lib/helm-types.ts";
import { resourceHref } from "@/lib/k8s-links.ts";
import { HelmAnalysis } from "@/src/components/ai/AnalysisPicker.tsx";
import { selectedCluster } from "@/src/lib/cluster.ts";
import { showToast } from "@/src/lib/toast-store.ts";
import { useHelmProgress } from "@/src/lib/use-helm-progress.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";
import { Ago, ReleaseStatus } from "./HelmReleases.tsx";
import HelmRollbackReview from "./HelmRollbackReview.tsx";
import HelmSourcePicker from "./HelmSourcePicker.tsx";
import HelmUninstall from "./HelmUninstall.tsx";
import HelmUpgradeReview from "./HelmUpgradeReview.tsx";

const HISTORY_COLUMNS: Column[] = [
  { key: "revision", label: "Revision", width: "64px", align: "right" },
  { key: "status", label: "Status", width: "112px" },
  { key: "chartVersion", label: "Chart version", width: "96px" },
  { key: "appVersion", label: "App version", width: "96px" },
  { key: "updated", label: "Updated", width: "72px" },
  { key: "description", label: "Description", width: "minmax(0, 3fr)" },
  { key: "actions", label: "", width: "72px" },
];

const RESOURCE_COLUMNS: Column[] = [
  { key: "kind", label: "Kind", width: "200px" },
  { key: "namespace", label: "Namespace", width: "180px" },
  { key: "name", label: "Name" },
];

const WRITE_LABEL = {
  install: ["Installing…", "Install"],
  upgrade: ["Upgrading…", "Upgrade"],
  rollback: ["Rolling back…", "Rollback"],
  uninstall: ["Uninstalling…", "Uninstall"],
} as const;

const TOOL_LABEL = { flux: "Flux", argocd: "Argo CD" } as const;
// The GitOps composite-id prefix of each tool's application (gitops toolPrefixForApp).
const TOOL_ID_PREFIX = { flux: "flux-hr", argocd: "argo" } as const;

function ManagedNotice({ managedBy }: { managedBy: HelmManagedBy }) {
  if (managedBy.tool === "k8scenter") {
    return (
      <Alert variant="info" className="mb-6">
        This is k8sCenter's own release; upgrade it with Helm or your GitOps
        tool.
      </Alert>
    );
  }
  const { namespace, name, tool } = managedBy;
  const appHref =
    namespace && name
      ? `/gitops/applications/${encodeURIComponent(`${TOOL_ID_PREFIX[tool]}:${namespace}:${name}`)}`
      : null;
  return (
    <Alert variant="info" className="mb-6">
      Managed by {TOOL_LABEL[tool]}; change it there.{" "}
      <a href="/gitops/applications" className="text-brand hover:underline">
        GitOps applications
      </a>
      {appHref && (
        <>
          {" "}
          <a href={appHref} className="text-brand hover:underline">
            This application
          </a>
        </>
      )}
    </Alert>
  );
}

function SourceSection({
  release,
  info,
  onChanged,
}: {
  release: Detail;
  info: HelmSourceInfo | null;
  onChanged: (tracking?: HelmTracking) => void;
}) {
  const t = release.tracking as HelmTracking;
  const [picking, setPicking] = useState(false);
  const [unlinking, setUnlinking] = useState(false);
  const [busy, setBusy] = useState(false);
  const [repoName, setRepoName] = useState<string | undefined>();
  const linkedRepoId =
    t.source?.kind === "repository" ? t.source.ref : undefined;

  useEffect(() => {
    if (!linkedRepoId) return;
    let stale = false;
    apiGet<HelmRepositoryOption[]>("/v1/helm/repositories")
      .then((res) => {
        const hit = Array.isArray(res.data)
          ? res.data.find((r) => String(r.id) === linkedRepoId)
          : undefined;
        if (!stale) setRepoName(hit?.name);
      })
      .catch(() => {});
    return () => {
      stale = true;
    };
  }, [linkedRepoId]);
  const base = `/v1/helm/releases/${encodeURIComponent(release.namespace)}/${encodeURIComponent(release.name)}/source`;

  const unlink = async () => {
    setBusy(true);
    try {
      await apiDelete(base);
      showToast("Source unlinked", "success");
      setUnlinking(false);
      onChanged();
    } catch (err) {
      showToast(helmErrorMessage(err, "Failed to unlink the source"), "error");
    } finally {
      setBusy(false);
    }
  };

  const how = t.source
    ? t.source.method === "matched"
      ? "matched automatically"
      : `set by ${info?.link?.linkedBy ?? "a user"}`
    : null;
  return (
    <section id="source" className="mb-8">
      <h2 className="text-lg font-medium text-text-primary mb-3">Source</h2>
      {helmStatusExplanation(t.status, t.source?.kind) && (
        <p className="text-sm text-text-secondary mb-3">
          {helmStatusExplanation(t.status, t.source?.kind)}
        </p>
      )}
      <dl className="grid grid-cols-2 sm:grid-cols-3 gap-x-6 gap-y-3 text-sm mb-3">
        <Field
          label="Source"
          value={
            t.source
              ? helmSourceLabel(t.source.kind, t.source.ref, repoName)
              : "None"
          }
        />
        {how && <Field label="Linked" value={how} />}
        <Field label="Latest version" value={t.latest || "—"} />
        <Field
          label="Last checked"
          value={t.checkedAt ? <Ago iso={t.checkedAt} /> : "Never"}
        />
        <Field label="Last seen" value={<Ago iso={t.lastSeen} />} />
      </dl>
      <div className="flex gap-3">
        <Button variant="secondary" size="sm" onClick={() => setPicking(true)}>
          Change source
        </Button>
        {t.source && (
          <Button
            variant="secondary"
            size="sm"
            onClick={() => setUnlinking(true)}
          >
            Unlink
          </Button>
        )}
      </div>
      {picking && (
        <HelmSourcePicker
          namespace={release.namespace}
          name={release.name}
          chart={release.chart}
          candidates={info?.candidates ?? t.candidates ?? []}
          onClose={() => setPicking(false)}
          onSaved={(tracking) => {
            setPicking(false);
            onChanged(tracking);
          }}
        />
      )}
      {unlinking && (
        <ConfirmDialog
          title="Unlink source"
          message="Stop tracking versions for this release? It will not be matched automatically again."
          confirmLabel="Unlink"
          loading={busy}
          onConfirm={unlink}
          onCancel={() => setUnlinking(false)}
        />
      )}
    </section>
  );
}

export default function HelmReleaseDetail({
  namespace,
  name,
  linkCluster,
  installing = false,
  pollMs = 3000,
  maxWaitMs,
}: {
  namespace: string;
  name: string;
  /** The remote cluster a notification link is about, from `?cluster=`. */
  linkCluster?: string;
  /** From `?installing=1`: an install was just accepted; poll until it lands. */
  installing?: boolean;
  /** Detail poll interval after an upgrade or rollback starts. */
  pollMs?: number;
  /** How long to poll before giving up; 10 minutes by default. */
  maxWaitMs?: number;
}) {
  const isClient = useIsClient();
  const cluster = useSignalValue(selectedCluster);
  const [release, setRelease] = useState<Detail | null>(null);
  const [releasePin, setReleasePin] = useState<ClusterTarget | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [info, setInfo] = useState<HelmSourceInfo | null>(null);
  const [reloads, setReloads] = useState(0);
  const [upgrading, setUpgrading] = useState(false);
  const [rollbackTo, setRollbackTo] = useState<number | null>(null);
  const [uninstalling, setUninstalling] = useState(false);

  const path = `/v1/helm/releases/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`;

  // biome-ignore lint/correctness/useExhaustiveDependencies: `reloads` only re-runs the load after a link change
  useEffect(() => {
    if (!isClient) return;
    // A reload or a route change makes an answer still in flight stale.
    let cancelled = false;
    // The source endpoint 404s or errors without PostgreSQL; the section is
    // then hidden because the release carries no tracking either.
    apiGet<HelmSourceInfo>(`${path}/source`)
      .then((res) => !cancelled && setInfo(res.data))
      .catch(() => !cancelled && setInfo(null));
    const pin = currentTarget();
    apiGet<Detail>(path, { clusterId: pin.clusterId })
      .then((res) => {
        if (!cancelled) {
          setReleasePin(pin);
          setRelease(res.data);
        }
      })
      .catch((err) => {
        if (cancelled) return;
        if (err instanceof ApiError && err.status === 404) {
          // An install just accepted may not exist yet; the poll reports it.
          if (!installing) setError("Helm release not found.");
        } else {
          setError(
            err instanceof Error
              ? err.message
              : "Failed to load the Helm release",
          );
        }
      });
    return () => {
      cancelled = true;
    };
  }, [isClient, path, reloads]);

  const { progress, start } = useHelmProgress(
    path,
    pollMs,
    setRelease,
    maxWaitMs,
  );

  // biome-ignore lint/correctness/useExhaustiveDependencies: starts once, on mount
  useEffect(() => {
    if (!installing) return;
    start("install", 0, "");
    // A reload must not start watching the install over again.
    const url = new URL(globalThis.location.href);
    url.searchParams.delete("installing");
    globalThis.history.replaceState(globalThis.history.state, "", url);
  }, []);

  useEffect(() => {
    if (progress?.kind === "uninstall" && progress.phase === "done") {
      globalThis.location.assign("/helm");
    }
  }, [progress]);

  if (!isClient) return null;

  const reload = () => setReloads((n) => n + 1);
  const writable =
    !!release && !release.managedBy && progress?.phase !== "running";
  const canUpgrade = writable && !!release?.tracking?.source;

  return (
    <div>
      <div className="mb-4">
        <a href="/helm" className="text-sm text-brand hover:underline">
          Back to Helm releases
        </a>
      </div>

      {linkCluster && linkCluster !== cluster && (
        <Alert variant="info" className="mb-4">
          This link is about a release on another cluster, not the one selected
          now. Choose that cluster in the cluster picker to see it.
        </Alert>
      )}

      {progress && (
        <Alert
          variant={
            progress.phase === "failed" || progress.phase === "timeout"
              ? "error"
              : progress.phase === "done"
                ? "success"
                : "info"
          }
          className="mb-6"
        >
          {progress.phase === "running" && WRITE_LABEL[progress.kind][0]}
          {progress.phase === "done" &&
            {
              install: "Installed",
              upgrade: `Upgraded to ${progress.target}`,
              rollback: `Rolled back to revision ${progress.target}`,
              uninstall: "Uninstalled",
            }[progress.kind]}
          {progress.phase === "failed" &&
            `${WRITE_LABEL[progress.kind][1]} failed: ${progress.detail ?? ""}`}
          {progress.phase === "timeout" &&
            "Still waiting for the release to settle; reload to check."}
        </Alert>
      )}

      {error && (
        <p className="text-sm py-4" style={{ color: "var(--error)" }}>
          {error}
        </p>
      )}

      {!error && !release && (!progress || progress.phase === "running") && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {release && (
        <>
          <PageHeader
            title={release.name}
            badge={<ReleaseStatus status={release.status} />}
            description={
              <>
                Namespace <span className="font-mono">{release.namespace}</span>
              </>
            }
          >
            <HelmAnalysis release={release} pin={releasePin} />
            {writable && (
              <>
                {canUpgrade && (
                  <Button onClick={() => setUpgrading(true)}>Upgrade</Button>
                )}
                <Button
                  variant="secondary"
                  style={{ color: "var(--error)" }}
                  onClick={() => setUninstalling(true)}
                >
                  Uninstall
                </Button>
              </>
            )}
          </PageHeader>

          <dl className="grid grid-cols-2 sm:grid-cols-3 gap-x-6 gap-y-3 text-sm mb-8">
            <Field
              label="Chart"
              mono
              value={
                release.chart ? `${release.chart} ${release.chartVersion}` : "—"
              }
            />
            <Field label="App version" mono value={release.appVersion || "—"} />
            <Field label="Revision" mono value={release.revision} />
            <Field label="Last updated" value={<Ago iso={release.updated} />} />
            <Field
              label="First deployed"
              value={
                release.firstDeployed ? (
                  <Ago iso={release.firstDeployed} />
                ) : (
                  "—"
                )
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

          {release.managedBy && <ManagedNotice managedBy={release.managedBy} />}

          {release.tracking && (
            <SourceSection
              release={release}
              info={info}
              onChanged={(tracking) => {
                if (tracking) setRelease({ ...release, tracking });
                // The saved or removed link changes the candidates and who set it.
                setReloads((n) => n + 1);
              }}
            />
          )}

          <h2 className="text-lg font-medium text-text-primary mb-3">
            History
          </h2>
          <div className="mb-8">
            <ResourceTable
              columns={HISTORY_COLUMNS}
              chevron={false}
              rows={release.history.map((h) => ({
                id: String(h.revision),
                cells: {
                  revision: h.revision,
                  status: <ReleaseStatus status={h.status} />,
                  chartVersion: (
                    <span className="font-mono">{h.chartVersion || "—"}</span>
                  ),
                  appVersion: (
                    <span className="font-mono">{h.appVersion || "—"}</span>
                  ),
                  updated: <Ago iso={h.updated} />,
                  description: (
                    <span
                      className="line-clamp-2 text-text-secondary"
                      title={h.description}
                    >
                      {h.description || "—"}
                    </span>
                  ),
                  actions:
                    writable && h.revision < release.revision ? (
                      <button
                        type="button"
                        onClick={() => setRollbackTo(h.revision)}
                        className="text-brand hover:underline"
                      >
                        Roll back
                      </button>
                    ) : null,
                },
              }))}
            />
          </div>

          <h2 className="text-lg font-medium text-text-primary mb-3">
            Resources
          </h2>
          {release.resourcesError ? (
            <p className="text-sm text-text-muted">{release.resourcesError}</p>
          ) : release.resources.length === 0 ? (
            <p className="text-sm text-text-muted">
              The release manifest declares no resources.
            </p>
          ) : (
            <ResourceTable
              columns={RESOURCE_COLUMNS}
              chevron={false}
              rows={release.resources.map((r, i) => {
                const href = resourceHref(r.kind, r.namespace, r.name);
                return {
                  id: `${i}-${r.kind}/${r.namespace ?? ""}/${r.name}`,
                  cells: {
                    kind: r.kind,
                    namespace: r.namespace || "—",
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

      {release && upgrading && (
        <HelmUpgradeReview
          namespace={namespace}
          name={name}
          revision={release.revision}
          currentVersion={release.chartVersion}
          onClose={() => setUpgrading(false)}
          onConflict={reload}
          onStarted={(replaced, version) => {
            setUpgrading(false);
            start("upgrade", replaced, version);
          }}
        />
      )}
      {release && uninstalling && (
        <HelmUninstall
          namespace={namespace}
          name={name}
          revision={release.revision}
          onClose={() => setUninstalling(false)}
          onConflict={reload}
          onStarted={() => {
            setUninstalling(false);
            start("uninstall", release.revision, "");
          }}
        />
      )}
      {release && rollbackTo !== null && (
        <HelmRollbackReview
          namespace={namespace}
          name={name}
          revision={release.revision}
          target={rollbackTo}
          onClose={() => setRollbackTo(null)}
          onConflict={reload}
          onStarted={(replaced) => {
            start("rollback", replaced, String(rollbackTo));
            setRollbackTo(null);
          }}
        />
      )}
    </div>
  );
}
