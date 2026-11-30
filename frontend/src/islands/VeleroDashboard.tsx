import { useCallback, useEffect, useRef, useState } from "react";
import BarRow from "@/components/charts/BarRow.tsx";
import Donut from "@/components/charts/Donut.tsx";
import {
  type RestoreSource,
  RestoreSourceDialog,
} from "@/components/rubrik/RestoreSourceDialog.tsx";
import { useRubrikLink } from "@/components/rubrik/RubrikLink.tsx";
import { RubrikNamespacePanel } from "@/components/rubrik/RubrikNamespacePanel.tsx";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import { KpiTile } from "@/components/ui/KpiTile.tsx";
import { LegendRow } from "@/components/ui/LegendRow.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { StatusDot } from "@/components/ui/StatusDot.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import {
  BackupsResourceTable,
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
import { age } from "@/lib/format.ts";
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
import VeleroBackupWizard from "@/src/islands/VeleroBackupWizard.tsx";
import VeleroRestoreWizard from "@/src/islands/VeleroRestoreWizard.tsx";
import VeleroScheduleWizard from "@/src/islands/VeleroScheduleWizard.tsx";
import { clusterEpoch, selectedCluster } from "@/src/lib/cluster.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { rubrikStatus } from "@/src/lib/rubrik-status.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { RSC_FAILURE, useRubrikList } from "@/src/lib/use-rubrik-list.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

type Tab = "overview" | "backups" | "restores" | "schedules";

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
  const [restores, setRestores] = useState<Restore[]>([]);
  const [schedules, setSchedules] = useState<Schedule[]>([]);
  const [locations, setLocations] = useState<LocationsResponse | null>(null);
  const [denied, setDenied] = useState<Denied>(NOT_DENIED);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  const [refreshing, setRefreshing] = useState(false);
  const [deleting, setDeleting] = useState<string | null>(null);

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

  async function handleDeleteBackup(ns: string, name: string) {
    if (
      !confirm(`Delete backup "${name}"? This will remove the backup data.`)
    ) {
      return;
    }
    setDeleting(`backup-${ns}-${name}`);
    try {
      await apiDelete(`/v1/velero/backups/${ns}/${name}`);
      await fetchData();
    } catch {
      alert("Failed to delete backup");
    }
    setDeleting(null);
  }

  async function handleDeleteSchedule(ns: string, name: string) {
    if (!confirm(`Delete schedule "${name}"?`)) return;
    setDeleting(`schedule-${ns}-${name}`);
    try {
      await apiDelete(`/v1/velero/schedules/${ns}/${name}`);
      await fetchData();
    } catch {
      alert("Failed to delete schedule");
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
    overview: "Backup & Restore",
    backups: "Backups",
    restores: "Restores",
    schedules: "Schedules",
  };
  // A denied list's empty array is not a count of zero.
  const countOf = (list: ListName, n: number, noun: string) =>
    loading
      ? "Loading…"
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
    backups: "New Backup",
    restores: "New Restore",
    schedules: "New Schedule",
  };

  const pageTitle = titles[initialTab];
  const pageSubtitle = subtitles[initialTab];
  const createLabel = createLabels[initialTab];

  return (
    <div
      style={{
        padding: "24px",
        display: "flex",
        flexDirection: "column",
        gap: "20px",
      }}
    >
      {/* ── Page header ──────────────────────────────────────────── */}
      <div
        style={{
          display: "flex",
          alignItems: "flex-start",
          justifyContent: "space-between",
          gap: "16px",
        }}
      >
        <div>
          <h1
            style={{
              margin: 0,
              fontSize: "24px",
              fontWeight: 700,
              letterSpacing: "-0.02em",
              color: "var(--text-primary)",
              lineHeight: 1.2,
            }}
          >
            {pageTitle}
          </h1>
          <p
            style={{
              margin: "4px 0 0",
              fontSize: "13px",
              color: "var(--text-muted)",
            }}
          >
            {pageSubtitle}
          </p>
        </div>
        <div
          style={{
            display: "flex",
            alignItems: "center",
            gap: "8px",
            flexShrink: 0,
          }}
        >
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
              <svg
                width="14"
                height="14"
                viewBox="0 0 16 16"
                fill="none"
                stroke="currentColor"
                strokeWidth="2.5"
                style={{ marginRight: "4px", verticalAlign: "middle" }}
              >
                <path d="M4 8h8M8 4v8" />
              </svg>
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
        </div>
      </div>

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
      {error && (
        <div
          style={{
            borderRadius: "9px",
            border:
              "1px solid color-mix(in srgb, var(--error) 30%, transparent)",
            background: "color-mix(in srgb, var(--error) 10%, transparent)",
            padding: "12px 16px",
            fontSize: "13px",
            color: "var(--error)",
          }}
        >
          {error}
        </div>
      )}

      {/* ── Velero not detected ──────────────────────────────────── */}
      {notDetected && !loading && (
        <WidgetShell title="Velero Not Detected">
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
              View Velero Installation Docs &rarr;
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
                <BackupsResourceTable
                  backups={veleroListed("backups") ? filteredBackups : []}
                  deleting={deleting}
                  onDelete={handleDeleteBackup}
                  rubrik={filteredRubrik}
                  onOpenRubrik={openRubrikPanel}
                />
              ) : (
                <SchedulesResourceTable
                  schedules={veleroListed("schedules") ? filteredSchedules : []}
                  deleting={deleting}
                  onDelete={handleDeleteSchedule}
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
          Rubrik: {RSC_FAILURE[fresh.error ?? ""] ?? "RSC could not be asked"}.
          The Rubrik rows show what RSC last returned, fetched{" "}
          {timeAgo(fresh.fetchedAt)}.
        </Alert>
      );
    }
    case "rsc_failing":
      return (
        <Alert variant="warning">
          Rubrik: {RSC_FAILURE[list.reason ?? ""] ?? "RSC could not be asked"}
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
        <Alert variant="info">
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
        </Alert>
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
          State: {copy.word}
        </span>
      )}
      {lastRun && <span>Last evaluated {age(lastRun)} ago</span>}
      <a
        href="/backup/assurance"
        className="text-[var(--accent)] hover:underline"
      >
        View recovery readiness &rarr;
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

function VeleroOverview({
  denied,
  backups,
  restores,
  schedules,
  locations,
  status,
}: {
  /** Lists the user may not read: no tile, bar or donut claims a zero. */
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
  const failedBackups = backups.filter(
    (b) => getPhaseCategory(b.phase) === "error",
  ).length;
  const warnBackups = backups.filter(
    (b) => getPhaseCategory(b.phase) === "warning",
  ).length;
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
      ? [{ value: warnBackups, color: "var(--warning)", label: "Partial" }]
      : []),
    ...(inProgressBackups > 0
      ? [
          {
            value: inProgressBackups,
            color: "var(--info)",
            label: "In Progress",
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
  const vslCount = locations?.volumeSnapshotLocations.length ?? status.vslCount;
  // The bars share one scale, taken from the lists the user may read.
  const barMax = Math.max(
    denied.backups ? 0 : backups.length,
    denied.restores ? 0 : restores.length,
    denied.schedules ? 0 : schedules.length,
    1,
  );

  return (
    <div
      style={{
        display: "flex",
        flexDirection: "column",
        gap: "20px",
      }}
    >
      {/* Row 1: 2×2 KPI tiles */}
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
            color="var(--accent)"
            href="/backup/backups"
          />
        )}
        {!denied.restores && (
          <KpiTile
            label="Restores"
            value={restores.length}
            color="var(--success)"
            href="/backup/restores"
          />
        )}
        {!denied.schedules && (
          <KpiTile
            label="Schedules"
            value={schedules.length}
            color="var(--warning)"
            href="/backup/schedules"
          />
        )}
        <KpiTile
          label="Storage Locations"
          value={bslCount}
          color="var(--info)"
        />
      </div>

      {/* Row 2: Backup health donut + Storage location list */}
      <div
        style={{
          display: "flex",
          flexWrap: "wrap",
          gap: "12px",
        }}
      >
        {/* Backup health donut */}
        <WidgetShell
          title="Backup Health"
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
                        fontWeight: 700,
                        fontVariantNumeric: "tabular-nums",
                        color: "var(--text-primary)",
                      }}
                    >
                      {backups.length}
                    </div>
                    <div
                      style={{
                        fontSize: "10px",
                        fontWeight: 600,
                        letterSpacing: "0.05em",
                        textTransform: "uppercase",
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
                <LegendRow
                  color="var(--success)"
                  label="Completed"
                  count={successBackups}
                />
                <LegendRow
                  color="var(--error)"
                  label="Failed"
                  count={failedBackups}
                />
                <LegendRow
                  color="var(--warning)"
                  label="Partial"
                  count={warnBackups}
                />
                <LegendRow
                  color="var(--info)"
                  label="In Progress"
                  count={inProgressBackups}
                />
              </div>
            </div>
          )}
        </WidgetShell>

        {/* Resource counts bar chart */}
        <WidgetShell
          title="Velero Resources"
          style={{ flex: "2 1 300px", minWidth: "260px" }}
        >
          <div style={{ paddingTop: "4px" }}>
            {!denied.backups && (
              <BarRow
                label="Backups"
                value={backups.length}
                max={barMax}
                suffix={String(backups.length)}
                color="var(--accent)"
              />
            )}
            {!denied.restores && (
              <BarRow
                label="Restores"
                value={restores.length}
                max={barMax}
                suffix={String(restores.length)}
                color="var(--success)"
              />
            )}
            {!denied.schedules && (
              <BarRow
                label="Schedules"
                value={schedules.length}
                max={barMax}
                suffix={String(schedules.length)}
                color="var(--warning)"
              />
            )}
            <BarRow
              label="BSLs"
              value={bslCount}
              max={Math.max(bslCount, vslCount, 1)}
              suffix={String(bslCount)}
              color="var(--info)"
            />
          </div>
        </WidgetShell>
      </div>

      {/* Row 3: Recent backups list */}
      {backups.length > 0 && (
        <WidgetShell
          title="Recent Backups"
          action={
            <a
              href="/backup/backups"
              style={{ fontSize: "12px", color: "var(--accent)" }}
              className="hover:underline"
            >
              View all &rarr;
            </a>
          }
        >
          <div style={{ display: "flex", flexDirection: "column", gap: "2px" }}>
            {/* Not links: there is no per-backup detail page. */}
            {backups.slice(0, 5).map((b) => (
              <div
                key={`${b.namespace}/${b.name}`}
                style={{
                  display: "flex",
                  alignItems: "center",
                  gap: "10px",
                  padding: "8px 0",
                  borderBottom:
                    "1px solid color-mix(in srgb, var(--border-primary) 50%, transparent)",
                }}
              >
                <StatusDot status={phaseTone(b.phase)} />
                <span
                  style={{
                    flex: 1,
                    fontSize: "13px",
                    fontWeight: 500,
                    color: "var(--text-primary)",
                    fontFamily: "var(--font-mono, monospace)",
                    overflow: "hidden",
                    textOverflow: "ellipsis",
                    whiteSpace: "nowrap",
                  }}
                >
                  {b.name}
                </span>
                <StatusBadge label={b.phase} tone={phaseTone(b.phase)} />
                <span
                  style={{
                    fontSize: "12px",
                    color: "var(--text-muted)",
                    fontVariantNumeric: "tabular-nums",
                    flexShrink: 0,
                  }}
                >
                  {b.startTime ? age(b.startTime) : "—"}
                </span>
              </div>
            ))}
          </div>
        </WidgetShell>
      )}

      {/* Row 4: Storage locations */}
      {locations && locations.backupStorageLocations.length > 0 && (
        <WidgetShell title="Backup Storage Locations">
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
                <StatusDot status={phaseTone(bsl.phase)} />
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
                  <span
                    style={{
                      fontSize: "10px",
                      fontWeight: 600,
                      letterSpacing: "0.05em",
                      textTransform: "uppercase",
                      color: "var(--text-muted)",
                    }}
                  >
                    default
                  </span>
                )}
                <span style={{ fontSize: "12px", color: "var(--text-muted)" }}>
                  {bsl.provider}
                </span>
                <StatusBadge label={bsl.phase} tone={phaseTone(bsl.phase)} />
              </div>
            ))}
          </div>
        </WidgetShell>
      )}
    </div>
  );
}
