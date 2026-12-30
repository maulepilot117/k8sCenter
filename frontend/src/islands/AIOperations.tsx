import {
  lazy,
  type ReactNode,
  Suspense,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type CanaryStatus,
  type MonitorFinding,
  type MonitorView,
  type OperationsSnapshot,
  operationsAPI,
  validThread,
} from "@/lib/ai-api.ts";
import { ApiError } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import { useExpired } from "@/src/components/ai/ConsentReview.tsx";
import { Glyph } from "@/src/components/ai/Conversation.tsx";
import { confirmDiscard } from "@/src/components/ai/confirmDiscard.ts";
import {
  MonitorEditor,
  type MonitorFilter,
  MonitorReview,
  targetRef,
} from "@/src/components/ai/MonitorEditor.tsx";
import { RuleSimulator } from "@/src/components/ai/RuleSimulator.tsx";
import { makeTarget, openInvestigation } from "@/src/lib/ai-context.ts";
import {
  assistantError,
  type PinnedScope,
  useAIScope,
  watchScope,
} from "@/src/lib/ai-session.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const Governance = lazy(async () => ({
  default: (await import("./AISettings.tsx")).Governance,
}));

function GovernancePanel({ scope }: { scope: PinnedScope }) {
  const [open, setOpen] = useState(() => location.hash === "#governance");
  useEffect(() => {
    const follow = () => {
      const next = location.hash === "#governance";
      if (open && !next && !confirmDiscard()) {
        history.replaceState(history.state, "", "#governance");
        return;
      }
      setOpen(next);
    };
    window.addEventListener("hashchange", follow);
    return () => window.removeEventListener("hashchange", follow);
  }, [open]);
  const section = useRef<HTMLElement>(null);
  useEffect(() => {
    if (open) section.current?.scrollIntoView({ block: "start" });
  }, [open]);
  return (
    <section id="governance" ref={section} className={panel}>
      <Button
        variant="secondary"
        aria-expanded={open}
        onClick={() => {
          if (open && !confirmDiscard()) return;
          history.replaceState(
            history.state,
            "",
            location.pathname + location.search + (open ? "" : "#governance"),
          );
          setOpen(!open);
        }}
      >
        Governance
      </Button>
      {open && (
        <Suspense fallback={<p role="status">Loading governance…</p>}>
          <Governance scope={scope} />
        </Suspense>
      )}
    </section>
  );
}

type FindingDetail = MonitorFinding & { destination?: string };
type Client = ReturnType<typeof operationsAPI>;
type PauseResult = Awaited<ReturnType<Client["pause"]>>;
const panel = "min-w-0 rounded-xl border border-border-primary bg-surface p-4";
const link = "text-accent hover:underline";
const muted = "text-text-secondary";
const row =
  "flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle py-2.5";
function when(timestamp?: string) {
  return timestamp && Date.parse(timestamp) > 0
    ? new Date(timestamp).toLocaleString()
    : "Time unavailable";
}

function readLink(scope: PinnedScope) {
  const params = new URLSearchParams(location.search);
  const get = (key: string) => params.get(key) ?? "";
  const finding = get("finding");
  const filter: MonitorFilter = {
    namespace: get("namespace"),
    resource: get("resource"),
    name: get("name"),
    uid: get("uid"),
    alert: get("alert"),
  };
  const { namespace, resource, name, uid, alert } = filter;
  if (
    [...params.keys()].some((k) => params.getAll(k).length !== 1 || !get(k)) ||
    (params.has("finding") && !validThread(finding)) ||
    ((params.has("clusterId") ||
      params.has("generation") ||
      Object.values(filter).some(Boolean)) &&
      (get("clusterId") !== scope.clusterId ||
        get("generation") !== scope.generation)) ||
    Object.values(filter).some((v) => v && !/^[\w.-]{1,253}$/.test(v)) ||
    ((name || resource || uid) &&
      (!namespace ||
        !makeTarget(scope, resource, namespace, name, uid || "pending"))) ||
    (alert && (!namespace || scope.clusterId !== "local")) ||
    (namespace && finding)
  )
    return null;
  return { filter: namespace ? filter : undefined, finding };
}

const titles = {
  operations: "AI Operations",
  monitors: "AI Monitors",
  approvals: "AI Approvals",
};
type View = keyof typeof titles;

export default function AIOperations({ view = "operations" }: { view?: View }) {
  const scope = useAIScope({ reloadOnRestore: true });
  const user = useSignalValue(useAuth().user);
  const ready = useSignalValue(useAuth().loadAttempted);
  const client = useIsClient();
  if (!client || (!ready && !scope))
    return <p role="status">Loading {titles[view]}…</p>;
  if (!scope || !user)
    return <p role="status">AI is unavailable for this account or cluster.</p>;
  const selection = readLink(scope);
  if (!selection || (view === "approvals" && selection.filter))
    return (
      <p role="alert">
        This link does not match the current cluster registration or target.{" "}
        <a className={link} href={`/ai/${view}`}>
          View current {view}
        </a>
      </p>
    );
  return (
    <Operations
      key={`${scope.key}:${view}`}
      view={view}
      scope={scope}
      userId={user.id}
      administrator={user.roles?.includes("admin") === true}
      filter={selection.filter}
      findingId={selection.finding}
    />
  );
}

function failure(e: unknown) {
  if (e instanceof ApiError) {
    if (e.status === 404)
      return "Finding or monitor unavailable. Check access and retention.";
    if (e.status === 409)
      return "The revision or registration changed. Refresh before continuing.";
    if (e.status === 400)
      return "Check the target, approved grant, budget and collection limits.";
  }
  return assistantError(e);
}

function Operations({
  view,
  scope,
  userId,
  administrator,
  filter,
  findingId,
}: {
  view: View;
  scope: PinnedScope;
  userId: string;
  administrator: boolean;
  filter?: MonitorFilter;
  findingId: string;
}) {
  const [data, setData] = useState<OperationsSnapshot>();
  // Stop stays reachable while the rest of the page refreshes. A read
  // started before Stop was confirmed cannot supersede that confirmation.
  const [canary, setCanary] = useState<CanaryStatus>();
  const [canaryStale, setCanaryStale] = useState(false);
  const canaryRevision = useRef(0);
  const [updated, setUpdated] = useState("");
  const [busy, setBusy] = useState(true);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [confirm, setConfirm] = useState(false);
  const [result, setResult] = useState<PauseResult>();
  const [editing, setEditing] = useState(!!filter);
  const [monitor, setMonitor] = useState<MonitorView>();
  const [finding, setFinding] = useState<FindingDetail>();
  const { key, clusterId, generation } = scope;
  const request = useRef<AbortController | null>(null);
  const detail = useRef<HTMLDivElement>(null);

  const run = useCallback(
    async (work: (api: Client, signal: AbortSignal) => Promise<void>) => {
      if (request.current) return;
      const c = new AbortController();
      request.current = c;
      const off = watchScope(key, c);
      setBusy(true);
      setError("");
      setNotice("");
      setConfirm(false);
      try {
        c.signal.throwIfAborted();
        await work(operationsAPI(clusterId, c.signal), c.signal);
      } catch (e) {
        if (!c.signal.aborted) {
          setError(failure(e));
          setMonitor(undefined);
          setFinding(undefined);
        }
      } finally {
        if (request.current === c) {
          request.current = null;
          setBusy(false);
        }
        off();
      }
    },
    [key, clusterId],
  );

  const snapshot = useCallback(
    async (api: Client, signal: AbortSignal) => {
      setData(undefined);
      setMonitor(undefined);
      setFinding(undefined);
      const revision = canaryRevision.current;
      let next: OperationsSnapshot;
      try {
        next = await api.snapshot();
        signal.throwIfAborted();
        if (next.clusterId !== clusterId || next.generation !== generation)
          throw new ApiError(409, 409, "Cluster changed");
      } catch (e) {
        if (!signal.aborted) {
          // A transient overview failure must not abort a pending Stop.
          // Keep only the emergency action, never cached receipt details.
          if (
            (e instanceof ApiError && (e.status === 429 || e.status >= 500)) ||
            e instanceof TypeError
          ) {
            setCanaryStale(true);
            setCanary((current) =>
              current?.state === "ready" || current?.state === "running"
                ? current
                : undefined,
            );
          } else setCanary(undefined);
        }
        throw e;
      }
      setCanaryStale(false);
      if (next.admin !== true || next.canary?.requested !== true)
        setCanary(undefined);
      else if (revision === canaryRevision.current) setCanary(next.canary);
      setData(next);
      setUpdated(new Date().toLocaleTimeString());
      return next;
    },
    [clusterId, generation],
  );

  const openFinding = useCallback(
    async (
      api: Client,
      signal: AbortSignal,
      id: string,
      selected?: MonitorView,
    ) => {
      setMonitor(undefined);
      setFinding(undefined);
      setEditing(false);
      const item = await api.finding(id);
      signal.throwIfAborted();
      if (
        item.jobId !== id ||
        (selected &&
          (item.monitorId !== selected.id ||
            item.revision !== selected.revision)) ||
        item.generation !== generation ||
        !validThread(item.monitorId)
      )
        throw new ApiError(404, 404, "Finding unavailable");
      if (!item.held || item.approved) {
        setFinding(item);
        return;
      }
      // The held prompt includes this run's observations. Its destination
      // comes from the live monitor at the same owner and revision.
      const m = await api.monitor(item.monitorId);
      signal.throwIfAborted();
      const { preview: p, config: c } = m;
      if (
        item.status !== "waiting" ||
        !Number.isSafeInteger(item.revision) ||
        item.revision < 1 ||
        m.state !== "active" ||
        m.id !== item.monitorId ||
        m.ownerId !== userId ||
        m.clusterId !== clusterId ||
        m.revision !== item.revision ||
        !c ||
        !p ||
        c.target !== item.target ||
        c.source !== item.source ||
        p.targets?.length !== 1 ||
        p.targets[0] !== item.target ||
        p.calls !== 1 ||
        !p.requiresApproval ||
        !p.routeId ||
        !(p.routeRev > 0) ||
        !p.model ||
        !p.profile ||
        !c.fields?.length ||
        !(c.budget?.outputTokens > 0) ||
        !(Date.parse(p.expiresAt) > Date.now())
      )
        throw new ApiError(409, 409, "Transfer changed");
      setFinding({
        ...item,
        expiresAt:
          Date.parse(p.expiresAt) < Date.parse(item.expiresAt)
            ? p.expiresAt
            : item.expiresAt,
        destination: `${p.model} via ${p.routeId} v${p.routeRev} · ${p.profile} · ${c.fields.join(", ")} · up to ${c.budget.outputTokens} output tokens`,
      });
    },
    [generation, clusterId, userId],
  );

  const refresh = useCallback(
    () =>
      run(async (api, signal) => {
        setResult(undefined);
        const next = await snapshot(api, signal);
        if (next.monitoring && findingId)
          await openFinding(api, signal, findingId);
      }),
    [run, snapshot, findingId, openFinding],
  );
  useEffect(() => {
    void refresh();
    return () => {
      request.current?.abort();
      request.current = null;
    };
  }, [refresh]);
  useEffect(() => {
    if ((monitor || finding || editing) && !busy) detail.current?.focus();
  }, [monitor, finding, editing, busy]);

  function saveMonitor(view: MonitorView, id?: string) {
    if (
      !validThread(view.id) ||
      view.clusterId !== clusterId ||
      ((view.config || view.preview || view.runs || view.collectionStatus) &&
        view.ownerId !== userId) ||
      (id && view.id !== id) ||
      !Number.isSafeInteger(view.revision) ||
      view.revision < 1
    )
      throw new ApiError(409, 409, "Monitor changed");
    setEditing(false);
    setFinding(undefined);
    setMonitor(view);
  }
  function dismiss() {
    if (filter || findingId) {
      window.location.assign(`/ai/${view}`);
      return;
    }
    setEditing(false);
    setMonitor(undefined);
    setFinding(undefined);
    setError("");
  }
  const inDetail = editing || !!monitor || !!finding;
  const overview = view === "operations";
  const pause = data?.paused;
  const admin = administrator && data?.admin === true;
  const approvals = data?.approvals?.filter(
    (a) => a.kind !== "monitor" || data.monitoring,
  );
  return (
    <div className="space-y-4 wrap-anywhere text-sm text-text-primary">
      <header className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="m-0 flex items-center gap-2 text-xl font-semibold tracking-tight">
            <span className="text-accent">
              <Glyph name="assistant" size={24} />
            </span>
            {titles[view]}
          </h1>
          <p className={muted}>
            {clusterId} · Registration {generation}{" "}
            {data && `· Updated ${updated}`}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <a className={link} href="/ai">
            AI workspace
          </a>
          {overview && data?.monitoring && (
            <a className={link} href="/ai/monitors">
              Monitors
            </a>
          )}
          {(!overview || filter || findingId) && (
            <a className={link} href="/ai/operations">
              All operations
            </a>
          )}
          <Button
            variant="secondary"
            disabled={busy}
            onClick={() => {
              if (confirmDiscard()) void refresh();
            }}
          >
            Refresh
          </Button>
          {overview && !filter && admin && (
            <Button
              variant={pause ? "primary" : "danger"}
              disabled={busy}
              onClick={() => setConfirm(true)}
            >
              {pause ? "Resume AI" : "Global pause"}
            </Button>
          )}
        </div>
      </header>
      {overview && administrator && canary && (
        <CanaryPanel
          scope={scope}
          status={canary}
          stale={canaryStale}
          onStopped={(stopped) => {
            canaryRevision.current++;
            setCanary((current) =>
              current?.state === "ready" || current?.state === "running"
                ? stopped
                : current,
            );
          }}
        />
      )}
      {admin && confirm && (
        <div className={panel}>
          <p className="mb-3">
            {pause
              ? "Resume AI across all clusters? Pressure limits still apply."
              : "Pause AI across all clusters? This cancels eligible jobs and stops dispatch. Submitted writes may still complete."}
          </p>
          <Button
            variant={pause ? "primary" : "danger"}
            onClick={() =>
              void run(async (api, signal) => {
                // Global pause must remain available even with unsaved edits.
                if (pause && !confirmDiscard()) return;
                setResult(undefined);
                const response = await api.pause(!pause);
                signal.throwIfAborted();
                setResult(response);
                await snapshot(api, signal);
              })
            }
          >
            {pause ? "Confirm resume" : "Confirm pause"}
          </Button>
          <Button variant="ghost" onClick={() => setConfirm(false)}>
            Cancel
          </Button>
        </div>
      )}
      {busy && <p role="status">Updating {titles[view]}…</p>}
      {error && (
        <p className="rounded-lg bg-surface p-3 text-warning" role="alert">
          {error}
        </p>
      )}
      {notice && <p role="status">{notice}</p>}
      {result && (
        <section className={panel}>
          <h2 className="font-semibold">
            Installation-wide {result.paused ? "pause" : "resume"} ·{" "}
            {result.canceled} canceled
          </h2>
          <p className={muted}>Submitted writes across all clusters</p>
          <Writes rows={result.submittedWrites} />
        </section>
      )}
      {pause && (
        <p
          className="rounded-lg border border-warning p-3 text-warning"
          role="status"
        >
          AI is paused across all clusters. Ordinary cluster management remains
          available.
        </p>
      )}
      {data?.monitoring && data.activityLimited && (
        <p role="status">
          Activity counts may be incomplete. Open a{" "}
          <a className={link} href="/ai/monitors">
            monitor
          </a>{" "}
          to check current access and runs.
        </p>
      )}
      {(view === "monitors" || filter || findingId) &&
        data &&
        !data.monitoring && (
          <p role="status">
            Monitoring unavailable. Check installation settings.
          </p>
        )}
      {data?.monitoring && inDetail && (
        <div ref={detail} tabIndex={-1} className={panel}>
          {editing && data.monitoring && (
            <MonitorEditor
              scope={scope}
              userId={userId}
              busy={busy}
              filter={filter}
              cancel={dismiss}
              preview={(config) =>
                void run(async (api, signal) => {
                  const draft = await api.draft(config);
                  signal.throwIfAborted();
                  if (
                    draft.state !== "draft" ||
                    draft.config?.target !== config.target
                  )
                    throw new ApiError(409, 409, "Draft changed");
                  saveMonitor(draft);
                })
              }
            />
          )}
          {monitor && (
            <MonitorReview
              monitor={monitor}
              paused={!!pause}
              busy={busy}
              activate={() =>
                void run(async (api, signal) => {
                  if (!confirmDiscard()) return;
                  if (
                    monitor.state !== "draft" ||
                    !(Date.parse(monitor.preview?.expiresAt ?? "") > Date.now())
                  )
                    throw new ApiError(409, 409, "Expired");
                  const active = await api.activate(monitor);
                  signal.throwIfAborted();
                  if (
                    active.id !== monitor.id ||
                    active.clusterId !== clusterId ||
                    active.state !== "active"
                  )
                    throw new ApiError(409, 409, "Activation failed");
                  setNotice("Monitor activated.");
                  await snapshot(api, signal);
                })
              }
              disable={() =>
                void run(async (api, signal) => {
                  if (!confirmDiscard()) return;
                  await api.disable(monitor);
                  signal.throwIfAborted();
                  setNotice("Monitor disabled.");
                  await snapshot(api, signal);
                })
              }
            />
          )}
          {monitor?.state === "active" && (
            <>
              {admin &&
                data.simulation === true &&
                data.monitoring &&
                pause === false &&
                !busy &&
                monitor.ownerId === userId &&
                monitor.config && (
                  <RuleSimulator
                    key={`${monitor.id}:${monitor.revision}`}
                    scope={scope}
                    monitor={monitor}
                  />
                )}
              {monitor.collectionStatus && (
                <p className="mt-3">
                  Collection status ·{" "}
                  {monitor.collectionStatus.result || "No sample"} · Next{" "}
                  {when(monitor.collectionStatus.nextAt)}
                </p>
              )}
              {monitor.runs !== undefined && (
                <div className="mt-3 space-y-2">
                  <h3 className="font-semibold">Monitor runs</h3>
                  {!monitor.runs?.length && <p>No runs for this revision.</p>}
                  {monitor.runs?.map((jobId) => (
                    <div key={jobId}>
                      <Button
                        size="sm"
                        variant="secondary"
                        disabled={busy}
                        onClick={() =>
                          void run((api, signal) =>
                            openFinding(api, signal, jobId, monitor),
                          )
                        }
                      >
                        Open run {jobId}
                      </Button>
                    </div>
                  ))}
                </div>
              )}
            </>
          )}
          {finding && (
            <Finding
              item={finding}
              scope={scope}
              disabled={busy || !!pause}
              approve={() =>
                void run(async (api, signal) => {
                  if (!confirmDiscard()) return;
                  if (!(Date.parse(finding.expiresAt) > Date.now()))
                    throw new ApiError(409, 409, "Approval expired");
                  await api.approve(finding);
                  signal.throwIfAborted();
                  setNotice("Transfer approved for this run.");
                  await snapshot(api, signal);
                })
              }
            />
          )}
          {!editing && (
            <Button
              className="mt-3"
              disabled={busy}
              variant="ghost"
              onClick={dismiss}
            >
              Close
            </Button>
          )}
        </div>
      )}
      {data && !filter && !findingId && (
        <>
          {overview && <Overview data={data} />}
          {overview && admin && <GovernancePanel scope={scope} />}
          <div
            className={
              view === "approvals" ? undefined : "grid gap-4 xl:grid-cols-2"
            }
          >
            {view !== "approvals" && data.monitoring && (
              <>
                <Section
                  title={overview ? "Monitors" : "Configured monitors"}
                  empty={
                    data.monitoring && !data.monitors?.length
                      ? "No monitors configured."
                      : ""
                  }
                  action={
                    data.monitoring && (
                      <Button
                        size="sm"
                        disabled={busy || inDetail}
                        onClick={() => {
                          setEditing(true);
                          setError("");
                          setNotice("");
                        }}
                      >
                        New monitor
                      </Button>
                    )
                  }
                >
                  {data.monitors?.map((m) => (
                    <div key={m.id} className={row}>
                      <div>
                        <p>
                          {m.state} · revision {m.revision}
                        </p>
                        <small>{m.id}</small>
                        <p className={muted}>
                          {m.collectionStatus
                            ? `${m.collectionStatus.result || "No sample"} · Next ${when(m.collectionStatus.nextAt)}`
                            : "No collection status"}
                        </p>
                      </div>
                      <Button
                        variant="secondary"
                        size="sm"
                        disabled={busy || inDetail}
                        onClick={() =>
                          void run(async (api, signal) => {
                            const item = await api.monitor(m.id);
                            signal.throwIfAborted();
                            saveMonitor(item, m.id);
                          })
                        }
                      >
                        Inspect monitor
                      </Button>
                    </div>
                  ))}
                </Section>
                <Section
                  title="Findings"
                  empty={
                    !data.findings?.length
                      ? "No findings reported. Silence does not establish workload health."
                      : ""
                  }
                >
                  {data.findings?.map((f) => (
                    <div key={f.id} className={row}>
                      <div>
                        {f.state} · {when(f.observedAt)}
                        <p className={muted}>
                          Monitor {f.monitorId} · v{f.revision}
                        </p>
                      </div>
                      <Button
                        variant="secondary"
                        size="sm"
                        disabled={busy || inDetail}
                        onClick={() =>
                          void run((api, signal) =>
                            openFinding(api, signal, f.id),
                          )
                        }
                      >
                        Open finding
                      </Button>
                    </div>
                  ))}
                </Section>
              </>
            )}
            {view !== "monitors" && (
              <Section
                title={overview ? "Approvals" : "Pending approvals"}
                empty={!approvals?.length ? "No pending approvals." : ""}
              >
                {approvals?.map((a) => (
                  <div className={row} key={a.id}>
                    <span>
                      {a.kind} · Expires {when(a.expiresAt)}
                    </span>
                    {validThread(a.id) &&
                      (a.kind === "monitor" ? (
                        <Button
                          size="sm"
                          variant="secondary"
                          disabled={busy || inDetail}
                          onClick={() =>
                            void run((api, signal) =>
                              openFinding(api, signal, a.id),
                            )
                          }
                        >
                          Review transfer
                        </Button>
                      ) : (
                        <a
                          className={link}
                          href={`/ai#${a.kind === "plan" ? "plan-" : ""}${a.id}`}
                        >
                          Review {a.kind}
                        </a>
                      ))}
                  </div>
                ))}
              </Section>
            )}
            {overview && (
              <>
                <Section
                  title="Running and queued jobs"
                  empty={!data.jobs?.length ? "No active jobs." : ""}
                >
                  {data.jobs?.map((j) => (
                    <div key={j.id} className={row}>
                      <span>
                        {j.pool} · {j.state}
                        <br />
                        <small>{j.id}</small>
                      </span>
                      <span>Expires {when(j.expiresAt)}</span>
                    </div>
                  ))}
                </Section>
                <Section title="Your submitted writes">
                  <Writes rows={data.submittedWrites} />
                </Section>
                <Section
                  title="Provider health"
                  empty={
                    !data.providers?.length ? "No provider observations." : ""
                  }
                >
                  <p className={muted}>
                    Last dispatch outcome by route. No live probe.
                  </p>
                  {data.providers?.map((p) => (
                    <div className={row} key={p.routeId}>
                      <span>{p.routeId}</span>
                      <span>
                        {p.state} · {when(p.observedAt)}
                      </span>
                    </div>
                  ))}
                </Section>
              </>
            )}
          </div>
          {overview && (
            <Section
              title="Audit activity"
              empty={!data.audit?.length ? "No recent activity." : ""}
            >
              {data.audit?.map((a) => (
                <div key={a.at + a.action + a.outcome} className={row}>
                  <span>
                    {a.action} · {a.outcome || "Pending"}
                  </span>
                  <span className={muted}>{when(a.at)}</span>
                </div>
              ))}
            </Section>
          )}
        </>
      )}
    </div>
  );
}

const canaryStates = new Map([
  ["locked", "Locked"],
  ["ready", "Ready"],
  ["running", "Running"],
  ["stopped", "Stopped"],
]);
const canaryReasons = new Map([
  ["awaiting_review", "Awaiting independent safety review."],
  ["operator_stop", "Stopped by an operator."],
  ["limit_reached", "The one-attempt limit was reached."],
  [
    "uncertain",
    "The outcome is uncertain. Check the target before taking further action.",
  ],
  ["health_failed", "The target did not pass health verification."],
  ["impact", "Unexpected impact detected."],
  ["access_changed", "Access changed."],
  ["unavailable", "A required service was unavailable."],
  ["unsafe", "Safety checks failed."],
]);

function CanaryPanel({
  scope,
  status,
  stale,
  onStopped,
}: {
  scope: PinnedScope;
  status: CanaryStatus;
  stale: boolean;
  onStopped: (status: CanaryStatus) => void;
}) {
  const [stopping, setStopping] = useState(false);
  const [failed, setFailed] = useState(false);
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);

  async function stopCanary() {
    if (request.current) return;
    const controller = new AbortController();
    request.current = controller;
    const off = watchScope(scope.key, controller);
    setFailed(false);
    setStopping(true);
    try {
      const signal = AbortSignal.any([
        controller.signal,
        AbortSignal.timeout(15000),
      ]);
      const next = await operationsAPI(scope.clusterId, signal).stopCanary();
      signal.throwIfAborted();
      if (next?.requested !== true || next.state !== "stopped") {
        setFailed(true);
        return;
      }
      onStopped(next);
    } catch {
      if (!controller.signal.aborted) setFailed(true);
    } finally {
      if (!controller.signal.aborted) setStopping(false);
      request.current = null;
      off();
    }
  }

  const { state, reason, operationId } = status;
  const active = state === "ready" || state === "running";
  return (
    <Section
      title="Remediation canary"
      action={
        active && (
          <Button
            variant="danger"
            loading={stopping}
            onClick={() => void stopCanary()}
          >
            {stopping ? "Stopping…" : "Stop canary"}
          </Button>
        )
      }
    >
      <div role="status">
        <p>
          <strong>
            {active && stale
              ? "Current status unavailable"
              : (canaryStates.get(state) ?? "Unavailable")}
          </strong>{" "}
          · Installation-wide
        </p>
        {state === "locked" && (
          <p>
            {canaryReasons.get(reason ?? "awaiting_review") ??
              "Independent safety review is required."}
          </p>
        )}
        {state === "stopped" && (
          <>
            <p>
              {canaryReasons.get(reason ?? "") ?? "Stop reason unavailable."}
            </p>
            {typeof operationId === "string" && validThread(operationId) && (
              <p>
                Operation ID <code>{operationId}</code>
              </p>
            )}
            <p className={muted}>
              A new canary requires fresh independent review.
            </p>
          </>
        )}
      </div>
      {active && (
        <p className={muted}>
          One scale attempt on one disposable target. Stop permanently revokes
          this approval. A submitted change may still complete.
        </p>
      )}
      {active && failed && (
        <p className="mt-2 text-warning" role="alert">
          Could not confirm the stop. Refresh to check the status or try Stop
          again.
        </p>
      )}
    </Section>
  );
}

function Section({
  title,
  action,
  empty,
  children,
}: {
  title: string;
  action?: ReactNode;
  empty?: string;
  children: ReactNode;
}) {
  return (
    <section className={panel}>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <h2 className="m-0 text-[1rem] font-semibold">{title}</h2>
        {action}
      </div>
      {empty && <p className={muted}>{empty}</p>}
      {children}
    </section>
  );
}

function Writes({ rows }: { rows: OperationsSnapshot["submittedWrites"] }) {
  if (!rows) return <p>Write history unavailable.</p>;
  if (!rows.length) return <p className={muted}>No submitted writes.</p>;
  return rows.map((w) => (
    <div key={w.id} className={row}>
      <span>
        {w.state} · {when(w.submittedAt)}
        <br />
        <small>{w.id}</small>
      </span>
      {w.planId && validThread(w.planId) && validThread(w.id) && (
        <a className={link} href={`/ai#operation-${w.id}.${w.planId}`}>
          View receipts
        </a>
      )}
    </div>
  ));
}

function Overview({ data }: { data: OperationsSnapshot }) {
  const { pressure: p, usage: u } = data;
  const sampled =
    p &&
    Date.parse(p.observedAt ?? "") > 0 &&
    [
      p.cpuBusy,
      p.memoryAvailable,
      p.processRSSBytes,
      p.ioWait,
      p.dbP95Ms,
    ].every(Number.isFinite);
  const missing = !sampled || p.unavailable || p.stale;
  const pressure =
    !p || p.unavailable
      ? "Unavailable"
      : p.stale
        ? "Stale"
        : !sampled
          ? "No sample"
          : p.recovering
            ? "Recovering"
            : p.paused
              ? "Throttled"
              : p.kubernetesPressure
                ? "Node pressure"
                : "Unthrottled";
  return (
    <section className={panel}>
      <dl className="grid grid-cols-2 gap-4 md:grid-cols-4">
        {(
          [
            ["Backlog", data.backlog],
            ["Dropped · 24h", data.dropped],
            ["Resource pressure", pressure],
            [
              "Process memory",
              missing
                ? "Unavailable"
                : `${(p.processRSSBytes / 1048576).toFixed(1)} MiB`,
            ],
          ] as const
        ).map(([label, value]) => (
          <div key={label}>
            <dt className={muted}>{label}</dt>
            <dd className="mt-1 text-lg font-semibold tabular-nums">
              {value ?? "Unavailable"}
            </dd>
          </div>
        ))}
      </dl>
      {p && (
        <p className="mt-2 text-text-secondary">
          {!missing &&
            `CPU ${p.cpuBusy.toFixed(1)}% · Memory available ${p.memoryAvailable.toFixed(1)}% · I/O wait ${p.ioWait.toFixed(1)}% · Database p95 ${p.dbP95Ms.toFixed(1)} ms · `}
          {p.recovering
            ? "Background dispatch limited · "
            : p.paused && "Background dispatch paused · "}
          Last worker report {when(p.lastWorkerAt)}
        </p>
      )}
      <h2 className="mt-4 border-t border-border-subtle pt-3 font-semibold">
        Your usage across clusters
      </h2>
      {u ? (
        <div className="flex flex-wrap gap-x-6 gap-y-1 tabular-nums">
          <span>
            {u.inputTokens.known} input tokens · {u.outputTokens.known} output
            tokens
          </span>
          {u.costs?.length ? (
            u.costs.map((c) => (
              <span key={c.currency}>
                {c.micros.known} {c.currency} micros · {c.micros.reserved}{" "}
                reserved
              </span>
            ))
          ) : (
            <span>No reported cost</span>
          )}
          <span>
            {u.unknownCostAttempts} unpriced · {u.uncertain} uncertain ·{" "}
            {u.pending} pending
          </span>
          <span>
            {u.inputTokens.unknownAttempts} unknown input ·{" "}
            {u.outputTokens.unknownAttempts} unknown output
          </span>
        </div>
      ) : (
        <p className={muted}>Token and cost totals unavailable.</p>
      )}
    </section>
  );
}

function Finding({
  item,
  scope,
  disabled,
  approve,
}: {
  item: FindingDetail;
  scope: PinnedScope;
  disabled: boolean;
  approve: () => void;
}) {
  const expired = useExpired(item.expiresAt);
  const target = targetRef(scope, item.target);
  const review =
    target && ["deployments", "services"].includes(target.resource);
  return (
    <div className="space-y-3">
      <h2 className="text-[1rem] font-semibold">Finding · {item.status}</h2>
      <p>
        {item.target} · {item.source} · {when(item.observedAt)}
      </p>
      {item.held && !item.approved ? (
        <>
          <p>
            Pending transfer ·{" "}
            {expired ? "Expired" : `Expires ${when(item.expiresAt)}`}
          </p>
          <p>{item.destination}</p>
          <p className="whitespace-pre-wrap">{item.prompt}</p>
          <Button
            disabled={
              disabled ||
              expired ||
              !item.prompt ||
              !item.expiresAt ||
              !item.destination ||
              !target
            }
            onClick={approve}
          >
            Approve this transfer
          </Button>
        </>
      ) : (
        <>
          <p className="whitespace-pre-wrap">
            {item.finding || "No evidence available."}
          </p>
          {target && item.finding && (
            <>
              <p className={muted}>
                Start a new investigation with your own permissions, refresh the
                evidence and review what will be sent. Monitor content and
                consent stay here. Any write needs a separate approval.
              </p>
              <Button
                disabled={disabled}
                onClick={() =>
                  openInvestigation(
                    target,
                    review ? "review-change" : "investigate",
                  )
                }
              >
                {review ? "Review proposal" : "Investigate with fresh evidence"}
              </Button>
            </>
          )}
        </>
      )}
    </div>
  );
}
