import {
  lazy,
  Suspense,
  useCallback,
  useEffect,
  useRef,
  useState,
} from "react";
import { Button } from "@/components/ui/Button.tsx";
import { DeferredPanel } from "@/components/ui/DeferredPanel.tsx";
import {
  investigationAPI,
  type ThreadSummary,
  validThread,
} from "@/lib/ai-api.ts";
import { useAuth } from "@/lib/auth.ts";
import { Glyph, iconButton } from "@/src/components/ai/Glyph.tsx";
import { MemoryPanel } from "@/src/components/ai/MemoryPanel.tsx";
import { RemoteTools } from "@/src/components/ai/RemoteTools.tsx";
import { Workflows } from "@/src/components/ai/Workflows.tsx";
import { WorkloadReview } from "@/src/components/ai/WorkloadEntry.tsx";
import {
  agentName,
  assistantError,
  type PinnedScope,
  useAIScope,
  watchScope,
} from "@/src/lib/ai-session.ts";
import { loadConversation } from "@/src/lib/load-conversation.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const WorkflowPage = lazy(async () => ({
  default: (await import("@/src/components/ai/WorkflowDialog.tsx"))
    .WorkflowPage,
}));

export default function AIWorkspace({
  page = "workspace",
}: {
  page?: "workspace" | "investigations" | "workflows";
}) {
  const scope = useAIScope({ reloadOnRestore: true });
  const ready = useSignalValue(useAuth().loadAttempted);
  const client = useIsClient();
  if (!client || (!ready && !scope))
    return <p role="status">Loading {page}…</p>;
  if (!scope)
    return <p role="status">AI is unavailable for this account or cluster.</p>;
  if (page === "workspace") return <Workspace key={scope.key} scope={scope} />;
  const history = page === "investigations";
  return (
    <div
      key={scope.key}
      className="space-y-4 wrap-anywhere text-sm text-text-primary"
    >
      <header className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0">
          <h1 className="m-0 flex items-center gap-2 text-xl font-semibold tracking-tight">
            <span className="text-accent">
              <Glyph name="assistant" size={24} />
            </span>
            {history ? "AI Investigations" : "AI Workflows"}
          </h1>
          <p className="text-text-secondary">
            {scope.clusterId} · Registration {scope.generation}
          </p>
        </div>
        {history ? (
          <a
            href="/ai"
            className="inline-flex items-center gap-2 rounded-md bg-accent px-4 py-2 text-sm font-medium text-(--bg-base)"
          >
            <Glyph name="plus" />
            New investigation
          </a>
        ) : (
          <RemoteTools scope={scope} />
        )}
      </header>
      <div className="rounded-xl border border-border-primary bg-surface">
        {history ? (
          <ThreadHistory scope={scope} />
        ) : (
          <Suspense fallback={<p role="status">Loading workflows…</p>}>
            <WorkflowPage scope={scope} />
          </Suspense>
        )}
      </div>
    </div>
  );
}

function replaceThread(id?: string) {
  history.replaceState(
    history.state,
    "",
    location.pathname + (id ? `#${id}` : ""),
  );
}

function Workspace({ scope }: { scope: PinnedScope }) {
  const [simple, setSimple] = useState<boolean>();
  const [id, setId] = useState(() =>
    validThread(location.hash.slice(1)) ? location.hash.slice(1) : undefined,
  );
  const [serial, setSerial] = useState(0);
  const [revision, refresh] = useState(0);
  const [latest, setLatest] = useState<ThreadSummary>();
  const [optional, setOptional] = useState(false);
  const [mobileHistory, setHistory] = useState(false);
  const [memoryId, setMemoryId] = useState<string>();
  const select = useCallback((id?: string) => {
    setMemoryId(undefined);
    setLatest(undefined);
    setId(id);
    setSerial((n) => n + 1);
    setHistory(false);
    replaceThread(id);
  }, []);
  const created = useCallback(
    (id: string, temporary: boolean) => {
      select(id);
      if (!temporary) refresh((n) => n + 1);
    },
    [select],
  );
  useEffect(() => {
    // Navigating to another fragment on /ai does not remount the island.
    const expand = (event: Event) => {
      const thread = (event as CustomEvent<string | undefined>).detail;
      if (thread && !validThread(thread)) return;
      select(thread || undefined);
      refresh((n) => n + 1);
    };
    window.addEventListener("kc:expand-assistant", expand);
    return () => window.removeEventListener("kc:expand-assistant", expand);
  }, [select]);
  useEffect(() => {
    // ClusterSwitcher changes signals synchronously before reloading. Strip
    // the fragment first so reload cannot apply this ID to another cluster.
    const guard = new AbortController();
    const detach = () => replaceThread();
    guard.signal.addEventListener("abort", detach);
    const stop = watchScope(scope.key, guard);
    return () => {
      guard.signal.removeEventListener("abort", detach);
      stop();
    };
  }, [scope.key]);
  return (
    <div className="flex h-[calc(100dvh-var(--topbar-height)-2*var(--content-padding,24px)-var(--fab-clearance))] min-h-[28rem] flex-col gap-4">
      <header className="flex flex-wrap items-center justify-between gap-2">
        <h1 className="m-0 flex items-center gap-2.5 text-xl font-semibold tracking-tight text-text-primary">
          <span className="text-accent">
            <Glyph name="assistant" size={24} />
          </span>
          AI workspace
        </h1>
        {simple === false && (
          <div className="flex flex-wrap items-center gap-2">
            <WorkloadReview workspace />
            <Button
              variant="secondary"
              size="sm"
              aria-expanded={optional}
              onClick={() => setOptional(!optional)}
            >
              Optional features
            </Button>
            {optional && (
              <>
                <MemoryPanel
                  key={serial}
                  scope={scope}
                  thread={latest?.id === id ? id : undefined}
                  onUse={(item) => {
                    select();
                    setMemoryId(item);
                  }}
                />
                <RemoteTools scope={scope} />
                <Workflows scope={scope} />
                <a
                  className="text-sm text-accent hover:underline"
                  href="/ai/workflows"
                >
                  All workflows
                </a>
              </>
            )}
          </div>
        )}
        <button
          type="button"
          aria-label="Thread history"
          aria-expanded={mobileHistory}
          className={`${iconButton} lg:hidden`}
          onClick={() => setHistory(!mobileHistory)}
        >
          <Glyph name="history" size={20} />
        </button>
        <a
          href="/settings/ai-preferences"
          className="hidden text-sm text-text-secondary hover:text-accent lg:block"
        >
          AI preferences
        </a>
      </header>
      <div className="relative flex min-h-0 flex-1 overflow-hidden rounded-xl border border-border-primary bg-base">
        <aside
          className={
            (mobileHistory ? "absolute inset-0 z-10 flex " : "hidden ") +
            "min-h-0 flex-col border-r border-border-subtle bg-surface lg:static lg:flex lg:w-60 xl:w-68"
          }
        >
          <ThreadHistory
            key={revision}
            scope={scope}
            selected={id}
            latest={latest}
            select={select}
          />
        </aside>
        <DeferredPanel
          key={serial}
          load={loadConversation}
          label="AI conversation"
          panelProps={{
            onSimple: setSimple,
            scope,
            investigationId: id,
            memoryId,
            mode: "full" as const,
            onCreated: created,
            onSummary: setLatest,
            onNew: () => select(),
            onClose: () => select(),
          }}
        />
      </div>
    </div>
  );
}

function ThreadHistory({
  scope,
  selected,
  latest,
  select,
}: {
  scope: PinnedScope;
  selected?: string;
  latest?: ThreadSummary;
  // The workspace selects inline. Standalone history links back to /ai.
  select?: (id?: string) => void;
}) {
  const [query, setQuery] = useState("");
  const [filter, setFilter] = useState({ query: "" });
  const [pending, setPending] = useState("");
  const [rows, setRows] = useState<ThreadSummary[]>([]);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const deleting = useRef<AbortController | null>(null);
  const current = useRef(selected);
  useEffect(() => {
    current.current = selected;
  }, [selected]);
  useEffect(() => () => deleting.current?.abort(), []);
  useEffect(() => {
    if (latest) {
      setRows((rows) =>
        rows.map((row) => (row.id === latest.id ? latest : row)),
      );
    }
  }, [latest]);
  const { key, clusterId } = scope;
  useEffect(() => {
    const c = new AbortController();
    const off = watchScope(key, c);
    setRows([]);
    setBusy(true);
    setPending("");
    setError("");
    investigationAPI(clusterId, c.signal)
      .history(filter.query)
      .then((data) => {
        if (!c.signal.aborted)
          setRows(data.filter((row) => validThread(row.id)));
      })
      .catch((err) => {
        if (!c.signal.aborted) setError(assistantError(err));
      })
      .finally(() => {
        if (!c.signal.aborted) setBusy(false);
      });
    return off;
  }, [key, clusterId, filter]);
  async function remove(id: string) {
    const c = new AbortController();
    deleting.current = c;
    const off = watchScope(key, c);
    setBusy(true);
    try {
      await investigationAPI(clusterId, c.signal).remove(id);
      c.signal.throwIfAborted();
      window.dispatchEvent(
        new CustomEvent("kc:ai-thread-deleted", { detail: id }),
      );
      if (current.current === id) select?.();
      setRows((rows) => rows.filter((row) => row.id !== id));
      setPending("");
    } catch (err) {
      if (!c.signal.aborted) setError(assistantError(err));
    } finally {
      deleting.current = null;
      off();
      setBusy(false);
    }
  }
  return (
    <>
      <div className="space-y-3 p-3">
        {select && (
          <Button
            onClick={() => select()}
            variant="secondary"
            className="w-full gap-2"
          >
            <Glyph name="plus" />
            New thread
          </Button>
        )}
        <form
          className="flex items-center gap-2 rounded-lg border border-border-subtle bg-base px-2.5 focus-within:border-accent"
          onSubmit={(e) => {
            e.preventDefault();
            if (!busy) setFilter({ query: query.trim() });
          }}
        >
          <input
            type="search"
            aria-label="Search history"
            placeholder="Search history"
            disabled={busy}
            className="min-w-0 flex-1 bg-transparent py-2 text-sm outline-none"
            value={query}
            onChange={(e) => {
              setQuery(e.target.value);
              if (!e.target.value) setFilter({ query: "" });
            }}
          />
          <button type="submit" aria-label="Search" className={iconButton}>
            <Glyph name="search" size={16} />
          </button>
        </form>
      </div>
      <div className="flex items-center justify-between px-4 text-xs font-medium text-text-secondary">
        <h2 className="m-0 text-xs font-medium">
          {filter.query ? "Search results" : "Private history"}
        </h2>
        <button
          className={iconButton}
          type="button"
          aria-label="Refresh history"
          disabled={busy}
          onClick={() => setFilter({ ...filter })}
        >
          <Glyph name="history" size={15} />
        </button>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto px-2 pb-4">
        {error ? (
          <p role="alert" className="mx-2 text-sm text-warning">
            {error}
          </p>
        ) : (
          !rows.length && (
            <div className="mx-2 text-sm leading-relaxed text-text-muted">
              {busy
                ? "Loading…"
                : filter.query
                  ? "No matching threads."
                  : "Saved investigations will appear here."}
              {!busy && !filter.query && (
                <p className="mt-4 text-xs leading-relaxed">
                  For live evidence, open a{" "}
                  <a href="/workloads/deployments" className="text-accent">
                    Deployment
                  </a>{" "}
                  and choose Investigate.
                </p>
              )}
            </div>
          )
        )}
        {rows.map((row) => (
          <div
            key={row.id}
            className={
              "mb-1 rounded-lg px-2 py-1 " +
              (row.id === selected ? "bg-accent-dim" : "hover:bg-hover")
            }
          >
            <div className="flex items-center gap-1">
              {select ? (
                <button
                  type="button"
                  className="min-w-0 flex-1 cursor-pointer py-2 text-left"
                  disabled={busy}
                  aria-current={row.id === selected ? "true" : undefined}
                  onClick={() => select(row.id)}
                >
                  <span className="block truncate text-sm font-medium">
                    {agentName(row.agentId)} ·{" "}
                    <span className="font-mono text-xs">
                      {row.id.slice(0, 8)}
                    </span>
                  </span>
                  <span className="text-xs text-text-secondary capitalize">
                    {row.state.replaceAll("_", " ")}
                  </span>
                </button>
              ) : (
                <a
                  href={busy ? undefined : `/ai#${row.id}`}
                  aria-disabled={busy || undefined}
                  className="flex min-w-0 flex-1 flex-wrap items-center justify-between gap-2 py-2 text-sm hover:text-accent aria-disabled:pointer-events-none aria-disabled:opacity-60"
                >
                  <span className="min-w-0 truncate font-medium">
                    {agentName(row.agentId)} · v{row.agentRev}
                    <span className="ml-3 font-mono text-xs text-text-secondary">
                      {row.id.slice(0, 8)}
                    </span>
                  </span>
                  <span className="flex items-center gap-3 text-xs text-text-secondary capitalize">
                    {row.state.replaceAll("_", " ")}
                    <Glyph name="arrow" />
                  </span>
                </a>
              )}
              <button
                type="button"
                aria-label={`Delete thread ${row.id.slice(0, 8)}`}
                disabled={busy}
                className={iconButton}
                onClick={() => setPending(row.id)}
              >
                <Glyph name="trash" size={15} />
              </button>
            </div>
            {pending === row.id && (
              <div className="pb-2 text-xs">
                Stop and delete this thread?
                <div className="mt-2 flex flex-wrap gap-1">
                  <Button
                    size="sm"
                    variant="danger"
                    disabled={busy}
                    onClick={() => void remove(row.id)}
                  >
                    Delete
                  </Button>
                  <Button
                    size="sm"
                    variant="ghost"
                    disabled={busy}
                    onClick={() => setPending("")}
                  >
                    Cancel
                  </Button>
                </div>
              </div>
            )}
          </div>
        ))}
      </div>
      <p className="m-0 border-t border-border-subtle p-4 text-xs text-text-secondary">
        History expires after 30 days.
      </p>
    </>
  );
}
