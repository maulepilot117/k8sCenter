import { useCallback, useEffect, useRef, useState } from "react";
import Donut from "@/components/charts/Donut.tsx";
import {
  type RestoreSource,
  RestoreSourceDialog,
} from "@/components/rubrik/RestoreSourceDialog.tsx";
import { useRubrikLink } from "@/components/rubrik/RubrikLink.tsx";
import {
  RubrikNamespacePanel,
  when,
} from "@/components/rubrik/RubrikNamespacePanel.tsx";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import { KpiTile } from "@/components/ui/KpiTile.tsx";
import { LegendRow } from "@/components/ui/LegendRow.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import {
  Ago,
  BackupsResourceTable,
  phaseLabel,
  rubrikBackupRows,
} from "@/components/velero/BackupsResourceTable.tsx";
import { RestoresResourceTable } from "@/components/velero/RestoresResourceTable.tsx";
import { SchedulesResourceTable } from "@/components/velero/SchedulesResourceTable.tsx";
import { phaseTone } from "@/components/velero/velero-utils.ts";
import { ApiError, apiDelete, apiGet } from "@/lib/api.ts";
import {
  type AssuranceStatus,
  countsAreCurrent,
  HONESTY_TEXT,
  surfaceStateCopy,
  surfaceStateFor,
} from "@/lib/backup-assurance-types.ts";
import type { RubrikInput } from "@/lib/protection-overview.ts";
import type {
  RubrikOperation,
  RubrikOperationList,
  RubrikSlaDomainList,
} from "@/lib/rubrik-types.ts";
import { timeAgo } from "@/lib/timeAgo.ts";
import type {
  Backup,
  LocationsResponse,
  Restore,
  Schedule,
  VeleroStatus,
} from "@/lib/velero-types.ts";
import { getPhaseCategory } from "@/lib/velero-types.ts";
import { AnalysisPicker } from "@/src/components/ai/AnalysisPicker.tsx";
import VeleroBackupWizard from "@/src/islands/VeleroBackupWizard.tsx";
import VeleroRestoreWizard from "@/src/islands/VeleroRestoreWizard.tsx";
import VeleroScheduleWizard from "@/src/islands/VeleroScheduleWizard.tsx";
import { clusterEpoch, selectedCluster } from "@/src/lib/cluster.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { rubrikStatus } from "@/src/lib/rubrik-status.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { rubrikStaleReason, useRubrikList } from "@/src/lib/use-rubrik-list.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

type Tab = "overview" | "backups" | "restores" | "schedules";

interface PendingDelete {
  kind: "backup" | "schedule";
  ns: string;
  name: string;
}

/** The three lists the page reads that can come back denied. */
type ListName = "backups" | "restores" | "schedules";

/**
 * Which lists the user may not read. The API answers a denied list with the
 * empty list plus `metadata.accessDenied`, so without this the page would
 * say "no backups" to someone who simply may not see them.
 */
type Denied = Record<ListName, boolean>;

const NOT_DENIED: Denied = {
  backups: false,
  restores: false,
  schedules: false,
};

/** "backups", "backups and schedules", "backups, restores and schedules". */
function joinLists(names: ListName[]): string {
  if (names.length <= 1) return names.join("");
  return `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

interface Props {
  initialTab?: Tab;
  /**
   * A Rubrik notification link's `?namespace=` and `?cluster=` (Backups
   * tab): that namespace's Rubrik panel opens once the list shows it.
   */
  linkNamespace?: string;
  linkCluster?: string;
}

// ---------------------------------------------------------------------------
// Shared data-fetch hook
// ---------------------------------------------------------------------------

export default function VeleroDashboard({
  initialTab = "backups",
  linkNamespace,
  linkCluster,
}: Props) {
  const isClient = useIsClient();
  const [status, setStatus] = useState<VeleroStatus | null>(null);
  const [backups, setBackups] = useState<Backup[]>([]);
  const [backupEpoch, setBackupEpoch] = useState<number>();
  const [restores, setRestores] = useState<Restore[]>([]);
  const [schedules, setSchedules] = useState<Schedule[]>([]);
  const [locations, setLocations] = useState<LocationsResponse | null>(null);
  const [denied, setDenied] = useState<Denied>(NOT_DENIED);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  const [refreshing, setRefreshing] = useState(false);
  const [deleting, setDeleting] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [pendingDelete, setPendingDelete] = useState<PendingDelete | null>(
    null,
  );

  const [backupWizardOpen, setBackupWizardOpen] = useState(false);
  const [restoreWizardOpen, setRestoreWizardOpen] = useState(false);
  const [scheduleWizardOpen, setScheduleWizardOpen] = useState(false);

  // Rubrik objects are listed with the Velero backups (provider column).
  const { list: rubrik, reload: reloadRubrik } = useRubrikList();
  const rubrikState = useSignalValue(rubrikStatus);
  /** The namespace whose Rubrik detail (snapshots) is open. */
  const [rubrikPanel, setRubrikPanel] = useState<string | null>(null);
  /** New restore is asking where to restore from. */
  const [restoreSourceOpen, setRestoreSourceOpen] = useState(false);
  /** The control that opened the Rubrik panel, focused again on close. */
  const rubrikOpener = useRef<HTMLElement | null>(null);
  /** Opening a namespace by hand answers a "not in your list" notice. */
  const openRubrikPanel = (ns: string) => {
    // A click that does not focus its button (Safari) leaves the body active:
    // that is no opener, and closing falls back to the namespace's row.
    const active = document.activeElement;
    rubrikOpener.current =
      active instanceof HTMLElement && active !== document.body ? active : null;
    rubrikLink.dismissNamespaceNotice();
    setRubrikPanel(ns);
  };
  // A Rubrik notification links to a namespace on the Backups page.
  const rubrikLink = useRubrikLink({
    linkNamespace: initialTab === "backups" ? linkNamespace : undefined,
    linkCluster: initialTab === "backups" ? linkCluster : undefined,
    list: rubrik,
    onOpen: setRubrikPanel,
  });
  // A write from the panel can change an object's snapshot or SLA: read the
  // rows again when it closes, keeping them on screen meanwhile.
  const closeRubrikPanel = useCallback(() => {
    // Focus goes back to the control that opened the panel. A panel a link
    // or New restore opened has none on the page: focus a row button of its
    // namespace instead, when the tab shows one.
    const opener = rubrikOpener.current;
    const back = opener?.isConnected
      ? opener
      : Array.from(
          document.querySelectorAll<HTMLElement>("[data-rubrik-namespace]"),
        ).find((el) => el.dataset.rubrikNamespace === rubrikPanel);
    rubrikOpener.current = null;
    setRubrikPanel(null);
    back?.focus();
    reloadRubrik({ quiet: true });
  }, [reloadRubrik, rubrikPanel]);

  // A cluster switch closes the Rubrik panel: its namespace and objects are
  // the previous cluster's, and a write from it would reach the new one.
  const cluster = useSignalValue(selectedCluster);
  const epoch = useSignalValue(clusterEpoch);
  useEffect(() => {
    void cluster;
    void epoch;
    rubrikOpener.current = null;
    setRubrikPanel(null);
    // The DELETE goes to the selected cluster, which is no longer this row's.
    setPendingDelete(null);
    setDeleteError(null);
  }, [cluster, epoch]);
  /**
   * Rubrik restores for the Restores tab. `failed` means the listing could
   * not be read; `truncated` that older restores exist than it holds.
   */
  const [rubrikRestores, setRubrikRestores] = useState<{
    ops: RubrikOperation[];
    failed?: boolean;
    truncated?: boolean;
  }>({ ops: [] });

  // The Restores tab lists Rubrik restores once Rubrik is readable here;
  // each Rubrik read (a Refresh, a cluster switch) reads them again.
  useEffect(() => {
    if (initialTab !== "restores" || rubrik.kind !== "loaded") {
      setRubrikRestores({ ops: [] });
      return;
    }
    let current = true;
    apiGet<RubrikOperationList>(RUBRIK_RESTORES_URL)
      .then((res) => {
        if (!current) return;
        setRubrikRestores({
          ops: res.data.operations ?? [],
          truncated: !!res.data.truncated,
        });
      })
      .catch(() => {
        if (current) setRubrikRestores({ ops: [], failed: true });
      });
    return () => {
      current = false;
    };
  }, [initialTab, rubrik]);

  /** SLA domain id to snapshot frequency, for the Schedules tab. */
  const [slaFrequency, setSlaFrequency] = useState<Record<string, number>>({});

  // The Schedules tab says how often each SLA domain runs. A failed or
  // refused read only leaves the frequency out.
  useEffect(() => {
    if (initialTab !== "schedules" || rubrik.kind !== "loaded") return;
    let current = true;
    apiGet<RubrikSlaDomainList>(SLA_DOMAINS_URL)
      .then((res) => {
        if (!current) return;
        const out: Record<string, number> = {};
        for (const d of res.data.slaDomains ?? []) out[d.id] = d.frequency;
        setSlaFrequency(out);
      })
      .catch(() => {
        if (current) setSlaFrequency({});
      });
    return () => {
      current = false;
    };
  }, [initialTab, rubrik]);

  async function fetchData() {
    const pin = clusterEpoch.peek();
    try {
      const [statusRes, backupsRes, restoresRes, schedulesRes, locationsRes] =
        await Promise.all([
          apiGet<VeleroStatus>("/v1/velero/status"),
          apiGet<Backup[]>("/v1/velero/backups"),
          apiGet<Restore[]>("/v1/velero/restores"),
          apiGet<Schedule[]>("/v1/velero/schedules"),
          apiGet<LocationsResponse>("/v1/velero/locations"),
        ]);
      setStatus(statusRes.data);
      setBackups(Array.isArray(backupsRes.data) ? backupsRes.data : []);
      setBackupEpoch(pin);
      setRestores(Array.isArray(restoresRes.data) ? restoresRes.data : []);
      setSchedules(Array.isArray(schedulesRes.data) ? schedulesRes.data : []);
      setLocations(locationsRes.data);
      setDenied({
        backups: backupsRes.metadata?.accessDenied === true,
        restores: restoresRes.metadata?.accessDenied === true,
        schedules: schedulesRes.metadata?.accessDenied === true,
      });
      setError(null);
    } catch {
      setError("Failed to load Velero data");
    }
  }

  // biome-ignore lint/correctness/useExhaustiveDependencies: loads once on mount; `fetchData` is recreated every render
  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchData().then(() => {
      setLoading(false);
    });
  }, []);

  // biome-ignore lint/correctness/useExhaustiveDependencies: reads the URL once on mount; `initialTab` is fixed for the page
  useEffect(() => {
    if (!IS_BROWSER) return;
    const params = new URLSearchParams(globalThis.location.search);
    if (params.get("action") === "create") {
      if (initialTab === "backups") setBackupWizardOpen(true);
      else if (initialTab === "restores") setRestoreWizardOpen(true);
      else if (initialTab === "schedules") setScheduleWizardOpen(true);
    }
  }, []);

  async function handleRefresh() {
    setRefreshing(true);
    reloadRubrik();
    await fetchData();
    setRefreshing(false);
  }

  async function handleDelete({ kind, ns, name }: PendingDelete) {
    setPendingDelete(null);
    setDeleteError(null);
    setDeleting(`${kind}-${ns}-${name}`);
    try {
      await apiDelete(`/v1/velero/${kind}s/${ns}/${name}`);
      await fetchData();
    } catch (err) {
      const reason = err instanceof ApiError && err.body?.error?.message;
      setDeleteError(
        `Could not delete the ${kind} "${name}"${reason ? `: ${reason}` : ""}`,
      );
    }
    setDeleting(null);
  }

  if (!isClient) return null;

  const notDetected = status && !status.detected;

  // Filter items by search
  const filteredBackups = backups.filter(
    (b) =>
      !search ||
      b.name.toLowerCase().includes(search.toLowerCase()) ||
      (b.scheduleName ?? "").toLowerCase().includes(search.toLowerCase()),
  );
  const filteredRestores = restores.filter(
    (r) =>
      !search ||
      r.name.toLowerCase().includes(search.toLowerCase()) ||
      (r.backupName ?? "").toLowerCase().includes(search.toLowerCase()),
  );
  const filteredSchedules = schedules.filter(
    (s) => !search || s.name.toLowerCase().includes(search.toLowerCase()),
  );
  const rubrikRows = rubrikBackupRows(rubrik);
  /** RSC object id to its name, for the Rubrik restore rows. */
  const rubrikObjectNames: Record<string, string> = {};
  for (const r of rubrikRows) rubrikObjectNames[r.id] = r.name;
  const filteredRubrik = rubrikRows.filter(
    (r) =>
      !search ||
      r.name.toLowerCase().includes(search.toLowerCase()) ||
      r.sla.toLowerCase().includes(search.toLowerCase()),
  );
  /** A Velero list can be shown: Velero installed, read, and not denied. */
  const veleroListed = (list: ListName) =>
    !error && !!status?.detected && !denied[list];
  /** Tabs that list Rubrik's items with Velero's. */
  const withRubrik = initialTab !== "overview";
  const rubrikCount =
    !loading && rubrikRows.length > 0
      ? ` · ${rubrikRows.length} Rubrik object${rubrikRows.length !== 1 ? "s" : ""}`
      : "";
  const restoreCount = rubrikRestores.ops.length;
  const rubrikRestoreCount =
    !loading && restoreCount > 0
      ? ` · ${restoreCount} Rubrik restore${restoreCount !== 1 ? "s" : ""}`
      : "";
  const filteredRubrikRestores = rubrikRestores.ops.filter(
    (op) =>
      !search ||
      op.namespace.toLowerCase().includes(search.toLowerCase()) ||
      (rubrikObjectNames[op.objectId] ?? "")
        .toLowerCase()
        .includes(search.toLowerCase()),
  );
  /** Namespaces the server says the user may restore a Rubrik snapshot for. */
  const rubrikRestorable =
    rubrik.kind === "loaded" && !rubrik.list.noAccess
      ? rubrik.list.namespaces
          .filter((r) => r.canRestore)
          .map((r) => r.namespace)
      : [];
  /** Whether the tab has Rubrik rows to show with Velero's. */
  const rubrikHasRows =
    initialTab === "restores" ? restoreCount > 0 : rubrikRows.length > 0;

  // ---------------------------------------------------------------------------
  // Page header labels
  // ---------------------------------------------------------------------------
  const titles: Record<Tab, string> = {
    overview: "Backup and restore",
    backups: "Backups",
    restores: "Restores",
    schedules: "Schedules",
  };
  // A denied list's empty array is not a count of zero.
  const countOf = (list: ListName, n: number, noun: string) =>
    loading
      ? "Loading…"
      : error
        ? "Could not load"
        : denied[list]
          ? "Not visible to you"
          : `${n} ${noun}${n !== 1 ? "s" : ""}`;
  const subtitles: Record<Tab, string> = {
    overview: "Velero backup and restore management",
    backups: countOf("backups", backups.length, "backup") + rubrikCount,
    restores:
      countOf("restores", restores.length, "restore") + rubrikRestoreCount,
    schedules: countOf("schedules", schedules.length, "schedule") + rubrikCount,
  };
  const createLabels: Partial<Record<Tab, string>> = {
    backups: "New backup",
    restores: "New restore",
    schedules: "New schedule",
  };

  const pageTitle = titles[initialTab];
  const pageSubtitle = subtitles[initialTab];
  const createLabel = createLabels[initialTab];

  return (
    <div>
      <PageHeader title={pageTitle} description={pageSubtitle}>
        {!loading && createLabel && (
          <Button
            type="button"
            variant="primary"
            onClick={() => {
              if (initialTab === "backups") setBackupWizardOpen(true);
              else if (initialTab === "restores") {
                // With a Rubrik namespace to restore, ask which provider.
                if (rubrikRestorable.length > 0) setRestoreSourceOpen(true);
                else setRestoreWizardOpen(true);
              } else if (initialTab === "schedules") {
                setScheduleWizardOpen(true);
              }
            }}
          >
            {createLabel}
          </Button>
        )}
        {!loading && (
          <Button
            type="button"
            variant="ghost"
            onClick={handleRefresh}
            disabled={refreshing}
          >
            {refreshing ? "Refreshing…" : "Refresh"}
          </Button>
        )}
      </PageHeader>

      <div className="flex flex-col gap-5">
        {/* ── Loading ──────────────────────────────────────────────── */}
        {loading && (
          <div
            style={{
              display: "flex",
              justifyContent: "center",
              padding: "48px 0",
            }}
          >
            <Spinner />
          </div>
        )}

        {/* ── Error ────────────────────────────────────────────────── */}
        {error && <Alert variant="error">{error}</Alert>}
        {deleteError && <Alert variant="error">{deleteError}</Alert>}

        {/* ── Velero not detected ──────────────────────────────────── */}
        {notDetected && !loading && (
          <WidgetShell title="Velero not detected">
            <div style={{ textAlign: "center", padding: "16px 0" }}>
              <p
                style={{
                  fontSize: "13px",
                  color: "var(--text-muted)",
                  margin: "0 0 16px",
                }}
              >
                Velero CRDs were not found in this cluster. Install Velero to
                enable backup and restore functionality.
              </p>
              <a
                href="https://velero.io/docs/v1.12/basic-install/"
                target="_blank"
                rel="noopener noreferrer"
                style={{ fontSize: "13px", color: "var(--accent)" }}
                className="hover:underline"
              >
                View Velero installation docs
              </a>
            </div>
          </WidgetShell>
        )}

        {/* ── Main content (Velero detected, not loading) ──────────── */}
        {!loading && !error && status?.detected && (
          <>
            {initialTab === "overview" && <AssuranceStrip />}

            {initialTab === "overview" && (
              <DeniedListsNote
                counts
                names={(Object.keys(denied) as ListName[]).filter(
                  (k) => denied[k],
                )}
              />
            )}

            {initialTab === "overview" && (
              <VeleroOverview
                denied={denied}
                backups={backups}
                restores={restores}
                schedules={schedules}
                locations={locations}
                status={status}
              />
            )}

            {initialTab !== "overview" && denied[initialTab] && (
              <DeniedListsNote names={[initialTab]} />
            )}
          </>
        )}

        {/* ── Backups and Schedules: Velero and Rubrik, one row each ── */}
        {/* Rubrik rows show whether or not Velero is installed or readable. */}
        {!loading && withRubrik && (
          <>
            {rubrikLink.notice}
            <RubrikNote list={rubrik} />
            {initialTab === "restores" && rubrikRestores.failed && (
              <Alert variant="warning">
                The Rubrik restores could not be loaded.
              </Alert>
            )}
            {initialTab === "restores" && rubrikRestores.truncated && (
              <Alert variant="info">
                Showing the most recent Rubrik restores; older ones are not
                listed.
              </Alert>
            )}
            {(veleroListed(initialTab) || rubrikHasRows) && (
              <>
                <div style={{ maxWidth: "320px" }}>
                  <SearchBar
                    value={search}
                    onInput={setSearch}
                    placeholder="Search…"
                  />
                </div>
                {initialTab === "restores" ? (
                  <RestoresResourceTable
                    restores={veleroListed("restores") ? filteredRestores : []}
                    rubrik={filteredRubrikRestores}
                    objectNames={rubrikObjectNames}
                  />
                ) : initialTab === "backups" ? (
                  <>
                    {veleroListed("backups") && epoch === backupEpoch && (
                      <AnalysisPicker
                        intent="backup"
                        sources={filteredBackups.map((b) => ({
                          clusterId: cluster,
                          resource: "backups",
                          group: "velero.io",
                          namespace: b.namespace,
                          name: b.name,
                          uid: b.uid,
                        }))}
                      />
                    )}
                    <BackupsResourceTable
                      backups={veleroListed("backups") ? filteredBackups : []}
                      deleting={deleting}
                      onDelete={(ns, name) =>
                        setPendingDelete({ kind: "backup", ns, name })
                      }
                      rubrik={filteredRubrik}
                      onOpenRubrik={openRubrikPanel}
                    />
                  </>
                ) : (
                  <SchedulesResourceTable
                    schedules={
                      veleroListed("schedules") ? filteredSchedules : []
                    }
                    deleting={deleting}
                    onDelete={(ns, name) =>
                      setPendingDelete({ kind: "schedule", ns, name })
                    }
                    rubrik={filteredRubrik}
                    slaFrequency={slaFrequency}
                    onOpenRubrik={openRubrikPanel}
                  />
                )}
              </>
            )}
          </>
        )}
        {rubrikPanel && (
          <RubrikNamespacePanel
            key={rubrikPanel}
            namespace={rubrikPanel}
            writesEnabled={
              rubrikState.kind === "enabled" && rubrikState.status.writesEnabled
            }
            onClose={closeRubrikPanel}
          />
        )}

        {pendingDelete && (
          <ConfirmDialog
            title={`Delete ${pendingDelete.kind}`}
            message={
              pendingDelete.kind === "backup"
                ? `Velero deletes the backup "${pendingDelete.name}", its files in the backup storage location, its volume snapshots and the restore records made from it. This cannot be undone.`
                : `Velero stops making backups from the schedule "${pendingDelete.name}". Backups it has already made stay in storage.`
            }
            confirmLabel={`Delete ${pendingDelete.kind}`}
            typeToConfirm={pendingDelete.name}
            danger
            onConfirm={() => void handleDelete(pendingDelete)}
            onCancel={() => setPendingDelete(null)}
          />
        )}

        {restoreSourceOpen && (
          <RestoreSourceDialog
            veleroAvailable={veleroListed("backups")}
            rubrikNamespaces={rubrikRestorable}
            onClose={() => setRestoreSourceOpen(false)}
            onChoose={(source: RestoreSource) => {
              setRestoreSourceOpen(false);
              if (source.provider === "velero") setRestoreWizardOpen(true);
              else setRubrikPanel(source.namespace);
            }}
          />
        )}

        {/* ── Wizard modals ─────────────────────────────────────────── */}
        {backupWizardOpen && (
          <VeleroBackupWizard onClose={() => setBackupWizardOpen(false)} />
        )}
        {restoreWizardOpen && (
          <VeleroRestoreWizard onClose={() => setRestoreWizardOpen(false)} />
        )}
        {scheduleWizardOpen && (
          <VeleroScheduleWizard onClose={() => setScheduleWizardOpen(false)} />
        )}
      </div>
    </div>
  );
}

/**
 * Why the Backups page has no Rubrik rows, or why they may be out of date.
 * Says nothing when Rubrik is off, still loading, or not for this user, so a
 * Velero-only cluster looks as it did.
 */
function RubrikNote({ list }: { list: RubrikInput }) {
  switch (list.kind) {
    case "loaded": {
      // No grant anywhere: say how access is granted, so no Rubrik row is
      // not taken for nothing protected.
      if (list.list.noAccess) {
        return (
          <Alert variant="info">
            Rubrik: you do not have Rubrik read access in any namespace of this
            cluster. Access is granted per namespace with a Kubernetes Role
            allowing <code>get</code> on <code>protections</code> in the API
            group <code>rubrik.kubecenter.io</code>. Ask a cluster admin to bind
            one to you.
          </Alert>
        );
      }
      const fresh = list.list.freshness;
      if (!fresh?.stale) return null;
      return (
        <Alert variant="warning">
          Rubrik: {rubrikStaleReason(fresh.error)}. The Rubrik rows show what
          RSC last returned, fetched{" "}
          <span title={when(fresh.fetchedAt)}>{timeAgo(fresh.fetchedAt)}</span>.
        </Alert>
      );
    }
    case "rsc_failing":
      return (
        <Alert variant="warning">
          Rubrik: {rubrikStaleReason(list.reason)}
          {list.lastFetchedAt
            ? `; last fetched ${timeAgo(list.lastFetchedAt)}`
            : ""}
          .
        </Alert>
      );
    case "error":
      return (
        <Alert variant="warning">The Rubrik data could not be loaded.</Alert>
      );
    case "not_set_up":
      return (
        <p className="m-0 text-[13px] text-text-muted">
          Rubrik is not set up for this cluster.
          {list.setupLink && (
            <>
              {" "}
              <a
                className="text-accent underline"
                href="/settings/general#rubrik"
              >
                Set up Rubrik
              </a>
            </>
          )}
        </p>
      );
    default:
      return null;
  }
}

/**
 * Says which Velero lists the user may not read on this cluster, so an empty
 * table or a zero count is not taken for "none". Renders nothing when every
 * list was read.
 */
function DeniedListsNote({
  names,
  counts = false,
}: {
  names: ListName[];
  /** On the overview, whose counts the denied lists are missing from. */
  counts?: boolean;
}) {
  if (names.length === 0) return null;
  return (
    <div data-testid="velero-denied-note">
      <Alert variant="info">
        You may not list Velero {joinLists(names)} on this cluster
        {counts ? ", so the counts below leave them out" : ""}.
      </Alert>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Assurance strip — read-only cross-link to /backup/assurance
// ---------------------------------------------------------------------------

const ASSURANCE_STATUS_URL = "/v1/velero/assurance/status";
// Full literal: e2e/tests/api-routes.spec.ts checks every quoted "/v1/..."
// path is mounted.
const SLA_DOMAINS_URL = "/v1/rubrik/sla-domains";
const RUBRIK_RESTORES_URL = "/v1/rubrik/operations?kind=restore";

/**
 * One summary strip on the overview. Self-contained: it owns its own fetch so
 * the dashboard's state is untouched. Read-only by design — it links to the
 * assurance page and offers no restore action. A 501 (remote cluster) hides
 * the strip entirely; 403/503 and other failures show the six-state word
 * without counts, never a "no backups" claim.
 */
function AssuranceStrip() {
  const [assurance, setAssurance] = useState<AssuranceStatus | null>(null);
  const [httpStatus, setHttpStatus] = useState<number | undefined>(undefined);
  const [hidden, setHidden] = useState(false);
  const [ready, setReady] = useState(false);

  useEffect(() => {
    if (!IS_BROWSER) return;
    apiGet<AssuranceStatus>(ASSURANCE_STATUS_URL)
      .then((res) => {
        setAssurance(res.data);
      })
      .catch((err) => {
        if (err instanceof ApiError && err.status === 501) setHidden(true);
        setHttpStatus(err instanceof ApiError ? err.status : undefined);
      })
      .finally(() => {
        setReady(true);
      });
  }, []);

  if (hidden) return null;

  const state = surfaceStateFor(assurance, httpStatus);
  const copy = surfaceStateCopy(state);
  const current = ready && countsAreCurrent(state) && assurance;
  const lastRun = assurance?.runtime?.lastRunAt;

  return (
    <div
      data-testid="velero-assurance-strip"
      className="flex flex-wrap items-center gap-x-4 gap-y-1 rounded-md border border-[var(--border-primary)] px-4 py-3 text-sm text-[var(--text-secondary)]"
    >
      <span className="font-medium text-[var(--text-primary)]">
        Backup assurance
      </span>
      {!ready && <span>Checking…</span>}
      {ready && current && (
        <span data-testid="velero-assurance-open-count">
          {current.open.total} open{" "}
          {current.open.total === 1 ? "exception" : "exceptions"}
        </span>
      )}
      {ready && !current && (
        <span data-testid="velero-assurance-state" data-state={state}>
          {copy.sentence}
        </span>
      )}
      {lastRun && (
        <span title={when(lastRun)}>Last evaluated {timeAgo(lastRun)}</span>
      )}
      <a
        href="/backup/assurance"
        className="text-[var(--accent)] hover:underline"
      >
        View recovery readiness
      </a>
      <span
        data-testid="velero-assurance-honesty"
        className="basis-full text-xs text-[var(--text-muted)]"
      >
        Freshness is not demonstrated recoverability. {HONESTY_TEXT}
      </span>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Overview — glass WidgetShell cards
// ---------------------------------------------------------------------------

/** The lists show a partial failure in red, so its share is a paler red. */
const PARTIAL_COLOR = "color-mix(in srgb, var(--error) 50%, transparent)";

function VeleroOverview({
  denied,
  backups,
  restores,
  schedules,
  locations,
  status,
}: {
  /** Lists the user may not read: no tile or donut claims a zero. */
  denied: Denied;
  backups: Backup[];
  restores: Restore[];
  schedules: Schedule[];
  locations: LocationsResponse | null;
  status: VeleroStatus;
}) {
  // Donut segments for backups by phase category
  const successBackups = backups.filter(
    (b) => getPhaseCategory(b.phase) === "success",
  ).length;
  // getPhaseCategory reads "PartiallyFailed" as an error.
  const warnBackups = backups.filter(
    (b) => b.phase === "PartiallyFailed",
  ).length;
  const failedBackups =
    backups.filter((b) => getPhaseCategory(b.phase) === "error").length -
    warnBackups;
  const inProgressBackups = backups.filter(
    (b) => getPhaseCategory(b.phase) === "progress",
  ).length;
  const otherBackups =
    backups.length -
    successBackups -
    failedBackups -
    warnBackups -
    inProgressBackups;

  const backupDonutSegments = [
    ...(successBackups > 0
      ? [{ value: successBackups, color: "var(--success)", label: "Completed" }]
      : []),
    ...(failedBackups > 0
      ? [{ value: failedBackups, color: "var(--error)", label: "Failed" }]
      : []),
    ...(warnBackups > 0
      ? [
          {
            value: warnBackups,
            color: PARTIAL_COLOR,
            label: "Partially failed",
          },
        ]
      : []),
    ...(inProgressBackups > 0
      ? [
          {
            value: inProgressBackups,
            color: "var(--info)",
            label: "In progress",
          },
        ]
      : []),
    ...(otherBackups > 0
      ? [{ value: otherBackups, color: "var(--bg-elevated)", label: "Other" }]
      : []),
    // Placeholder when no backups
    ...(backups.length === 0
      ? [
          {
            value: 1,
            color: "var(--bg-elevated)",
            label: "No backups",
            placeholder: true,
          },
        ]
      : []),
  ];

  const bslCount = locations?.backupStorageLocations.length ?? status.bslCount;
  return (
    <div
      style={{
        display: "flex",
        flexDirection: "column",
        gap: "20px",
      }}
    >
      {/* Row 1: counts */}
      <div
        style={{
          display: "flex",
          flexWrap: "wrap",
          gap: "12px",
        }}
      >
        {!denied.backups && (
          <KpiTile
            label="Backups"
            value={backups.length}
            color="var(--text-primary)"
            href="/backup/backups"
          />
        )}
        {!denied.restores && (
          <KpiTile
            label="Restores"
            value={restores.length}
            color="var(--text-primary)"
            href="/backup/restores"
          />
        )}
        {!denied.schedules && (
          <KpiTile
            label="Schedules"
            value={schedules.length}
            color="var(--text-primary)"
            href="/backup/schedules"
          />
        )}
        <KpiTile
          label="Storage locations"
          value={bslCount}
          color="var(--text-primary)"
        />
      </div>

      {/* Row 2: the state of recent backups */}
      <div
        style={{
          display: "flex",
          flexWrap: "wrap",
          gap: "12px",
        }}
      >
        {/* Backup health donut */}
        <WidgetShell
          title="Backup health"
          style={{ flex: "1 1 260px", minWidth: "220px" }}
        >
          {denied.backups ? (
            <p
              data-testid="velero-health-denied"
              style={{
                margin: 0,
                fontSize: "13px",
                color: "var(--text-muted)",
              }}
            >
              Not visible to you: you may not list Velero backups on this
              cluster.
            </p>
          ) : (
            <div style={{ display: "flex", alignItems: "center", gap: "24px" }}>
              <Donut
                segments={backupDonutSegments}
                size={96}
                thickness={14}
                center={
                  <div style={{ textAlign: "center" }}>
                    <div
                      style={{
                        fontSize: "20px",
                        fontWeight: 500,
                        fontVariantNumeric: "tabular-nums",
                        color: "var(--text-primary)",
                      }}
                    >
                      {backups.length}
                    </div>
                    <div
                      style={{
                        fontSize: "11px",
                        color: "var(--text-muted)",
                      }}
                    >
                      total
                    </div>
                  </div>
                }
              />
              <div
                style={{ display: "flex", flexDirection: "column", gap: "6px" }}
              >
                {(
                  [
                    ["Completed", successBackups, "var(--success)"],
                    ["Failed", failedBackups, "var(--error)"],
                    ["Partially failed", warnBackups, PARTIAL_COLOR],
                    ["In progress", inProgressBackups, "var(--info)"],
                  ] as const
                ).map(([label, count, color]) => (
                  <LegendRow
                    key={label}
                    // A zero count is not colored.
                    color={count > 0 ? color : "var(--bg-elevated)"}
                    label={label}
                    count={count}
                  />
                ))}
              </div>
            </div>
          )}
        </WidgetShell>

        {backups.length > 0 && (
          <WidgetShell
            title="Recent backups"
            style={{ flex: "2 1 420px", minWidth: 0 }}
            action={
              <a
                href="/backup/backups"
                className="text-xs text-accent hover:underline"
              >
                View all
              </a>
            }
          >
            <div className="flex flex-col">
              {/* Not links: there is no per-backup detail page. */}
              {backups.slice(0, 5).map((b) => (
                <div
                  key={`${b.namespace}/${b.name}`}
                  className="flex items-center gap-3 border-b border-border-subtle py-2"
                >
                  <span
                    title={b.name}
                    className="min-w-0 flex-1 truncate font-mono text-[13px] font-medium text-text-primary"
                  >
                    {b.name}
                  </span>
                  <StatusBadge
                    label={phaseLabel(b.phase)}
                    tone={phaseTone(b.phase)}
                  />
                  <Ago iso={b.startTime} />
                </div>
              ))}
            </div>
          </WidgetShell>
        )}
      </div>

      {/* Row 3: storage locations */}
      {locations && locations.backupStorageLocations.length > 0 && (
        <WidgetShell title="Backup storage locations">
          <div style={{ display: "flex", flexDirection: "column", gap: "2px" }}>
            {locations.backupStorageLocations.map((bsl) => (
              <div
                key={`${bsl.namespace}/${bsl.name}`}
                style={{
                  display: "flex",
                  alignItems: "center",
                  gap: "10px",
                  padding: "8px 0",
                  borderBottom:
                    "1px solid color-mix(in srgb, var(--border-primary) 50%, transparent)",
                }}
              >
                <span
                  style={{
                    flex: 1,
                    fontSize: "13px",
                    fontWeight: 500,
                    color: "var(--text-primary)",
                    fontFamily: "var(--font-mono, monospace)",
                  }}
                >
                  {bsl.name}
                </span>
                {bsl.default && (
                  <span className="text-xs text-text-muted">Default</span>
                )}
                <span style={{ fontSize: "12px", color: "var(--text-muted)" }}>
                  {bsl.provider}
                </span>
                <StatusBadge
                  label={phaseLabel(bsl.phase, "Not checked yet")}
                  tone={phaseTone(bsl.phase)}
                />
              </div>
            ))}
          </div>
        </WidgetShell>
      )}
    </div>
  );
}
