import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type DiagnosticCode,
  type Investigation,
  savedModel,
  type ThreadSummary,
  validThread,
} from "@/lib/ai-api.ts";
import {
  type AIContext,
  analysisActions,
  contextRequest,
  defaultModelIndex,
  isAnalysis,
  questionFor,
  unavailableLogMessage,
  usesGraph,
} from "@/src/lib/ai-context.ts";
import {
  agentName,
  approvalDeadline,
  eligiblePods,
  type PinnedScope,
  parseAnswer,
  useInvestigation,
} from "@/src/lib/ai-session.ts";
import { showToast } from "@/src/lib/toast-store.ts";
import { ConsentReview, useExpired } from "./ConsentReview.tsx";
import { deadlineNotice, InvestigationClock } from "./InvestigationClock.tsx";
import { CheckedFacts, ReadPicker, supportsRead } from "./ReadPicker.tsx";
import { ScalePreview, WorkloadReview } from "./WorkloadReview.tsx";

const drawings = {
  assistant:
    "M12 4H6a3 3 0 0 0-3 3v14l5-4h10a3 3 0 0 0 3-3v-3 M18 2q.5 3.5 4 4-3.5.5-4 4-.5-3.5-4-4 3.5-.5 4-4Z",
  close: "M6 6l12 12M6 18 18 6",
  expand: "M14 4h6v6m0-6-7 7m-3 9H4v-6m0 6 7-7",
  plus: "M5 12h14M12 5v14",
  send: "M12 20V4M5 11l7-7 7 7",
  cluster: "m12 3 9 5-9 5-9-5 9-5Zm-9 9 9 5 9-5M3 16l9 5 9-5",
  arrow: "M4 12h15m-6-6 6 6-6 6",
  search: "M17 10.5a6.5 6.5 0 1 1-13 0 6.5 6.5 0 0 1 13 0Zm-2 4.5 6 6",
  history: "M3 11a9 9 0 1 1 2 7M3 4v7h7m2-4v6l3 2",
  trash: "M4 6h16M9 6V3h6v3M6 6l1 15h10l1-15m-8 4v7m4-7v7",
};
export function Glyph({
  name,
  size = 17,
}: {
  name: keyof typeof drawings;
  size?: number;
}) {
  return (
    <svg
      aria-hidden="true"
      width={size}
      height={size}
      className="shrink-0"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.7"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <path d={drawings[name]} />
    </svg>
  );
}
export const iconButton =
  "inline-flex size-8 shrink-0 cursor-pointer items-center justify-center rounded-lg text-text-secondary transition-colors hover:bg-hover hover:text-text-primary focus-visible:outline-2 focus-visible:outline-accent";
const promptOptions = [
  "What could explain a recent increase in pod restarts?",
  "How can I tell whether a rollout is stuck?",
  "Which checks should I run before scaling a workload?",
];
const states: Record<string, string> = {
  queued: "Queued",
  collecting: "Collecting evidence",
  running: "Generating answer",
  preparing: "Preparing final answer",
  complete: "Complete",
  denied: "Request denied or answer withheld",
  expired: "Expired",
  uncertain: "Delivery uncertain. Check usage before sending another request.",
  quota:
    "AI content quota reached. The latest update could not be saved. Check usage before sending another request.",
  canceled: "Canceled",
  paused: "Paused. Verify your access before resuming.",
  awaiting_consent: "Awaiting consent",
};
function outputLimitNotice(view: Investigation) {
  const limit = view.outputTokenLimit;
  const amount =
    limit && Number.isSafeInteger(limit) && limit > 0
      ? ` of ${limit.toLocaleString("en-US")} ${limit === 1 ? "token" : "tokens"}`
      : "";
  return `The model reached its output limit${amount} before finishing. The partial answer was withheld. Try a narrower question.`;
}

const diagnostics: Record<DiagnosticCode, (view: Investigation) => string> = {
  access_denied: () =>
    "Access denied. Ask an administrator to check your permissions.",
  provider_unreachable: () =>
    "Could not reach the model provider. Check the provider connection in AI settings.",
  active_timeout: () => "Active time limit reached. Try a narrower question.",
  output_limit: outputLimitNotice,
  unsafe_content: () =>
    "The answer failed data protection checks and was withheld. Ask for a short status summary without sensitive values.",
  answer_too_large: () =>
    "The answer was too large to display. Ask for a shorter summary.",
  scope_expired: () =>
    "Investigation authorization expired. Start a new thread to continue.",
  delivery_uncertain: () =>
    "Delivery is uncertain. Check usage before sending another request.",
};

function InvestigationStatus({
  view,
  elapsed,
}: {
  view: Investigation;
  elapsed: boolean;
}) {
  const { diagnosticCode, requestId, reason, state } = view;
  const code =
    ["denied", "expired", "uncertain"].includes(state) &&
    typeof diagnosticCode === "string" &&
    Object.hasOwn(diagnostics, diagnosticCode)
      ? diagnosticCode
      : undefined;
  let cause = code;
  if (!cause && state === "denied") {
    if (reason === "output_filtered") cause = "unsafe_content";
    if (reason === "output_limit") cause = "output_limit";
  }
  const deadline = deadlineNotice(state, elapsed, view.timingV2, reason);
  if (!cause) return deadline ?? states[state] ?? "Unavailable";
  // A timeout after settlement is denied. An interruption before confirmed
  // settlement stays uncertain or expired.
  const recorded =
    code &&
    state === "denied" &&
    (reason === "output_filtered" ||
      reason === "output_limit" ||
      code === "active_timeout" ||
      code === "scope_expired");
  const notice =
    state === "uncertain"
      ? (reason === "active_timeout" && deadline) ||
        diagnostics.delivery_uncertain(view)
      : diagnostics[cause](view);
  const details =
    code &&
    [
      `Support code: ${code}`,
      ...(typeof requestId === "string" && validThread(requestId)
        ? [`Request ID: ${requestId}`]
        : []),
    ].join("\n");
  return (
    <div className="min-w-0 flex-1 space-y-2">
      <p className="m-0">{notice}</p>
      {state !== "uncertain" && (
        <p className="m-0 text-xs">
          {recorded
            ? "This request was recorded. Exact usage may be unavailable."
            : "This request may count toward usage."}
        </p>
      )}
      {details && (
        <details className="text-xs">
          <summary className="cursor-pointer text-accent">
            Support details
          </summary>
          <pre className="select-all whitespace-pre-wrap wrap-anywhere">
            {details}
          </pre>
          <Button
            size="sm"
            variant="secondary"
            onClick={async () => {
              try {
                await navigator.clipboard.writeText(details);
                showToast("Support details copied.", "success");
              } catch {
                showToast(
                  "Select the support details and copy them manually.",
                  "error",
                );
              }
            }}
          >
            Copy details
          </Button>
        </details>
      )}
    </div>
  );
}
function Evidence({
  items,
}: {
  items: NonNullable<Investigation["evidence"]>;
}) {
  if (!items.length) return null;
  return (
    <section
      aria-label="Evidence"
      className="rounded-lg border border-border-subtle bg-surface text-sm"
    >
      <h3 className="m-0 px-3 py-2 text-xs font-semibold text-text-secondary">
        Evidence · {items.length}
      </h3>
      {items.some((e) => e.incomplete || e.truncated) && (
        <p className="m-0 px-3 pb-3 text-xs text-warning">
          {items.some((e) => e.kind === "graph" && e.incomplete)
            ? "Some dependencies could not be verified. Missing links do not rule out an impact."
            : "Some evidence is incomplete or truncated. Check the source before acting."}
        </p>
      )}
      {items.map((e) => (
        <details key={e.id} className="border-t border-border-subtle p-3">
          <summary className="cursor-pointer wrap-anywhere text-accent">
            {e.kind} · {e.target.split("/").slice(3, 5).join("/")}{" "}
            <time
              className="ml-1 text-xs text-text-secondary"
              dateTime={e.observedAt}
            >
              {new Date(e.observedAt).toLocaleString()}
            </time>
            {e.incomplete && " · Incomplete"}
            {e.truncated && " · Truncated"}
          </summary>
          <p className="wrap-anywhere font-mono text-xs text-text-muted">
            {e.target} · {e.id}
          </p>
          <pre className="max-h-72 overflow-auto whitespace-pre-wrap wrap-anywhere text-xs">
            {e.text || "No source content available."}
          </pre>
        </details>
      ))}
    </section>
  );
}
function Transcript({ view }: { view: Investigation }) {
  return (
    <>
      {view.scope.simple && view.target && <CheckedFacts view={view} />}
      {view.messages?.map((m, i) =>
        m.role === "user" ? (
          <div
            // biome-ignore lint/suspicious/noArrayIndexKey: thread messages are append-only and have no IDs
            key={i}
            className="ml-auto w-fit max-w-[90%] whitespace-pre-wrap wrap-anywhere rounded-xl rounded-tr-sm bg-accent-dim px-4 py-2.5 text-sm leading-relaxed"
          >
            {m.content}
          </div>
        ) : (
          // biome-ignore lint/suspicious/noArrayIndexKey: thread messages are append-only and have no IDs
          <div key={i} className="space-y-3 text-sm leading-relaxed">
            <div className="flex items-center gap-2 font-medium text-accent">
              <Glyph name="assistant" />
              Assistant
            </div>
            {parseAnswer(m.content).map((section, n) => (
              // biome-ignore lint/suspicious/noArrayIndexKey: sections within an immutable reply can repeat
              <section key={n}>
                <h3 className="mt-0 mb-1 text-sm font-semibold text-text-primary">
                  {section.title}
                </h3>
                <p className="m-0 whitespace-pre-wrap wrap-anywhere text-text-secondary">
                  {section.body}
                </p>
              </section>
            ))}
          </div>
        ),
      )}
      <Evidence items={view.evidence ?? []} />
    </>
  );
}

function ContextPreview({
  context,
  eligible,
  incomplete,
  autoRead,
}: {
  context: AIContext;
  eligible: boolean;
  incomplete: boolean;
  autoRead?: boolean;
}) {
  const { intent, target: t } = context;
  const logs = intent === "explain-selection";
  const review = intent === "review-change";
  const graph = intent === "investigate" && usesGraph(t.resource);
  return (
    <section
      aria-label="Investigation context"
      className="my-auto space-y-4 text-sm leading-relaxed"
    >
      <div className="flex items-center gap-2 font-medium text-accent">
        <Glyph name="assistant" size={20} />
        {isAnalysis(intent)
          ? analysisActions[intent].label
          : logs
            ? "Explain selected logs"
            : review
              ? "Review a change"
              : graph
                ? "Investigate with SRE"
                : "Investigate resource"}
      </div>
      <div className="space-y-2 rounded-lg border border-border-subtle bg-surface p-4 wrap-anywhere">
        <h3 className="m-0 text-base font-semibold text-text-primary">
          {t.namespace}/{t.name}
        </h3>
        <p className="m-0 font-mono text-xs text-text-secondary">
          {t.group}/{t.version}/{t.resource} · {t.clusterId}
        </p>
        <p className="m-0 font-mono text-xs text-text-muted">UID {t.uid}</p>
        {logs && (
          <div className="border-t border-border-subtle pt-2 font-mono text-xs">
            {t.since}
            <br />
            {t.until}
          </div>
        )}
      </div>
      <p className="text-text-secondary">
        {isAnalysis(intent)
          ? "Only the selected live resource and your question are in scope. Private notes, saved reports and prior approvals stay out of this request."
          : logs
            ? "The server will fetch current container logs between these timestamps, including both endpoints. Lines with matching timestamps may be included."
            : review
              ? "Describe the change in your own words. Only the live resource and your question are reviewed. Your YAML draft stays out of this request."
              : graph
                ? "The server will fetch permitted dependencies and, when authorized, Deployment status. Missing sources can leave gaps in the graph."
                : "The server will fetch permitted metadata for this resource."}
      </p>
      {eligible && graph && autoRead ? (
        <p className="text-warning">
          Sending shares your question and authorized workload evidence with the
          selected model without an approval prompt. This also applies to
          follow-ups.
        </p>
      ) : eligible ? (
        <p className="text-text-secondary">
          Send to prepare the evidence. Review the filtered request before
          allowing any transfer to the model.
        </p>
      ) : (
        <div role="alert" className="text-warning">
          {incomplete ? "Some permissions could not be verified. " : ""}
          {logs
            ? "No eligible model has log access for this profile."
            : review
              ? "Review requires an agent with level 2 or higher and read access to this resource."
              : graph
                ? "No eligible SRE model has dependency graph access."
                : "No eligible model has metadata access."}{" "}
          <a className="text-accent" href="/settings/ai-preferences">
            Check AI preferences
          </a>
        </div>
      )}
    </section>
  );
}

export interface ConversationProps {
  onSimple?: (simple: boolean) => void;
  memoryId?: string;
  context?: AIContext;
  investigationId?: string;
  mode: "panel" | "full";
  scope: PinnedScope;
  onClose: () => void;
  onCreated: (id: string, temporary: boolean) => void;
  onSummary?: (summary: ThreadSummary) => void;
  onNew: () => void;
}
export function Conversation({
  onSimple,
  memoryId,
  context,
  investigationId: id,
  mode,
  scope,
  onClose,
  onCreated,
  onSummary,
  onNew,
}: ConversationProps): React.JSX.Element {
  const {
    view,
    models: available,
    catalog,
    setCatalog,
    busy,
    error,
    live,
    phase,
    resumedAt,
    execute,
    incomplete,
  } = useInvestigation(scope, id, onCreated, context);
  const simple = !!catalog || !!view?.scope.simple;
  useEffect(() => {
    if (view || catalog || (!busy && !error)) onSimple?.(simple);
  }, [busy, catalog, error, onSimple, simple, view]);
  const selected = catalog && savedModel(catalog);
  const read =
    selected && !memoryId && supportsRead(selected, context)
      ? selected
      : undefined;
  const models = memoryId
    ? available.filter((m) => m.fields?.includes("memory"))
    : context
      ? available.filter((m) => contextRequest(context, m))
      : available;
  const [draft, setDraft] = useState(() =>
    context ? questionFor(context) : "",
  );
  const [temporary, setTemporary] = useState(!!memoryId);
  const [manualChoice, setChoice] = useState<number>();
  const choice =
    manualChoice ?? (memoryId ? 0 : defaultModelIndex(models, context));
  const [pod, setPod] = useState("");
  const box = useRef<HTMLTextAreaElement>(null);
  const feed = useRef<HTMLDivElement>(null);
  const panel = mode === "panel";
  const model = models[choice];
  const destination = view?.scope ?? model;
  const scopeExpired = useExpired(destination?.expiresAt);
  // The idle deadline belongs to the previous turn. Never apply it to a
  // follow-up or resume in flight, even while its old detail is still visible.
  const idleExpiry =
    !busy && (view?.state === "complete" || view?.state === "paused")
      ? view.idleExpiresAt
      : undefined;
  const idleExpired = useExpired(idleExpiry);
  const expired = scopeExpired || idleExpired;
  const awaitingApproval = view?.state === "awaiting_consent" && !busy;
  const previewExpiry = awaitingApproval ? view.approvalExpiresAt : undefined;
  const previewExpired = useExpired(previewExpiry);
  const deadline = approvalDeadline(view?.scope.expiresAt ?? "", previewExpiry);
  const elapsed =
    expired ||
    previewExpired ||
    (awaitingApproval && !Number.isFinite(deadline));
  const showClock =
    view &&
    Number.isFinite(deadline) &&
    !elapsed &&
    (busy === "stream" ||
      busy === "approve" ||
      busy === "message" ||
      busy === "resume" ||
      awaitingApproval ||
      view.canFollowUp ||
      ["queued", "running", "collecting"].includes(view.state));
  const clearTemporary = !!view?.temporary && expired;
  useEffect(() => {
    if (clearTemporary) {
      showToast(
        "Temporary thread expired and was cleared. Check usage before retrying any pending request.",
      );
      onNew();
    }
  }, [clearTemporary, onNew]);
  useEffect(() => {
    if (view && !view.temporary) {
      const { id, state, agentId, agentRev } = view;
      onSummary?.({ id, state, agentId, agentRev });
    }
  }, [view, onSummary]);
  const pods = view ? eligiblePods(view.scope, view.level) : [];
  const canAsk =
    !expired &&
    (id ? view?.state === "complete" && view.canFollowUp : !!model || !!read);
  const canStop =
    id &&
    (busy === "open" ||
      busy === "stream" ||
      error ||
      (!expired &&
        (view?.state === "paused" ||
          view?.state === "awaiting_consent" ||
          view?.canFollowUp)));
  const loading = !!busy;
  const limit = new TextEncoder().encode(draft).length > 16384;
  const canSend =
    canAsk &&
    !loading &&
    !limit &&
    draft.trim() !== "" &&
    (!pod || pods.includes(pod));
  const level = view?.level ?? model?.level;
  const send = async () => {
    if (!canSend) return;
    const ok = await execute(
      id
        ? { kind: "message", message: draft, pod }
        : read && catalog
          ? {
              kind: "read",
              model: read,
              defaultRevision: catalog.defaultRevision,
              message: draft,
              temporary,
              context,
            }
          : {
              kind: "create",
              message: draft,
              model,
              temporary,
              context,
              memoryId,
            },
      view,
    );
    if (ok) {
      setDraft("");
      setPod("");
    }
  };
  useEffect(() => {
    if (panel && canAsk && !loading) box.current?.focus();
  }, [panel, canAsk, loading]);
  useEffect(() => {
    const node = feed.current;
    if (!node || !view) return;
    if (view.preview && !busy)
      node
        .querySelector<HTMLElement>('[aria-label="Review transfer"]')
        ?.scrollIntoView({ block: "start" });
    else node.scrollTop = node.scrollHeight;
  }, [view, busy]);
  if (clearTemporary) return <p role="status">Temporary thread expired.</p>;
  return (
    <section
      aria-label="Conversation"
      className="flex min-h-0 min-w-0 flex-1 flex-col text-text-primary"
    >
      <header className="space-y-2 border-b border-border-subtle bg-surface px-4 py-3">
        <div className="flex items-center gap-2">
          {panel ? (
            <h2 className="m-0 flex min-w-0 flex-1 items-center gap-2 text-base font-semibold text-text-primary">
              <span className="text-accent">
                <Glyph name="assistant" size={21} />
              </span>
              AI assistant
            </h2>
          ) : (
            <h2 className="m-0 flex-1 truncate text-base font-semibold text-text-primary">
              {id
                ? view?.temporary
                  ? "Temporary thread"
                  : `Investigation · ${id.slice(0, 8)}`
                : simple && !context
                  ? "New chat"
                  : "New investigation"}
            </h2>
          )}
          {canStop && (
            <Button
              size="sm"
              variant="secondary"
              disabled={busy === "stop"}
              onClick={async () => {
                const stopped = await execute({ kind: "stop" }, view);
                if (stopped && !view) onNew();
              }}
            >
              Stop
            </Button>
          )}
          {panel && (
            <>
              <button
                type="button"
                className={iconButton}
                aria-label="New thread"
                title="New thread"
                onClick={onNew}
              >
                <Glyph name="plus" />
              </button>
              <button
                type="button"
                className={iconButton}
                aria-label="Open workspace"
                disabled={!!context}
                title={
                  context
                    ? "Send the request to open this investigation in the workspace"
                    : "Open workspace"
                }
                onClick={() => {
                  if (/^\/ai\/?$/.test(location.pathname)) {
                    window.dispatchEvent(
                      new CustomEvent("kc:expand-assistant", { detail: id }),
                    );
                    onClose();
                  } else {
                    window.location.assign(id ? `/ai#${id}` : "/ai");
                  }
                }}
              >
                <Glyph name="expand" />
              </button>
              <button
                type="button"
                className={iconButton}
                aria-label="Close assistant"
                title="Close assistant"
                onClick={onClose}
              >
                <Glyph name="close" />
              </button>
            </>
          )}
        </div>
        <div className="flex flex-wrap items-center gap-x-3 gap-y-2 text-xs text-text-secondary">
          <span className="inline-flex items-center gap-1.5 font-medium text-accent">
            <Glyph name="cluster" size={15} />
            <span className="wrap-anywhere">
              {scope.clusterId} /{" "}
              {context?.target.namespace ||
                view?.scope.namespaces?.join(", ") ||
                (simple ? "Chat" : "Granted namespaces")}
            </span>
          </span>
          {selected ? (
            <strong className="wrap-anywhere text-text-primary">
              {selected.model}
            </strong>
          ) : !id && models.length > 0 ? (
            <select
              aria-label="Agent and model"
              value={choice}
              disabled={loading}
              className="max-w-full cursor-pointer rounded-md border border-border-primary bg-elevated px-2 py-1 text-xs text-text-primary"
              onChange={(e) => setChoice(Number(e.target.value))}
            >
              {models.map((m, i) => (
                <option key={m.grantId + (m.assignmentId ?? "")} value={i}>
                  {m.agentName || agentName(m.agentId)} · {m.model}
                  {models.length > 1 ? ` · ${m.routeId.slice(0, 8)}` : ""}
                </option>
              ))}
            </select>
          ) : (
            view && (
              <strong className="wrap-anywhere text-text-primary">
                {!simple && agentName(view.agentId) + " · "}
                {view.scope.model}
              </strong>
            )
          )}
          {!view && model?.reviewedEndpoint ? (
            <span className="wrap-anywhere">
              Sends to {model.reviewedEndpoint}
            </span>
          ) : (
            !simple &&
            destination && (
              <>
                <span title={destination.routeId}>
                  Route{" "}
                  <span className="font-mono">
                    {destination.routeId.slice(0, 8)}
                  </span>
                </span>
                <span className="capitalize">{destination.profile}</span>
                <span>
                  {level != null ? `Level ${level}` : "Level unavailable"}
                </span>
              </>
            )
          )}
        </div>
        {showClock && (
          <InvestigationClock
            deadline={deadline}
            approval={awaitingApproval}
            followUp={!busy && view.state === "complete"}
            timing={view}
            idleExpiry={idleExpiry}
            resumedAt={resumedAt}
          />
        )}
      </header>
      <div
        ref={feed}
        className="min-h-0 flex-1 overflow-y-auto overscroll-contain"
      >
        <div className="mx-auto flex min-h-full w-full max-w-3xl flex-col gap-5 p-4 sm:p-5">
          {memoryId && (
            <div className="flex items-center justify-between gap-3 rounded-lg bg-accent-dim px-3 py-2 text-sm">
              <span>
                Memory · {memoryId.slice(0, 8)} · Temporary chat
                <span className="block text-xs text-text-secondary">
                  {model || loading
                    ? "Review the transfer before sending data to the model."
                    : "No model has a memory grant on this cluster."}
                </span>
              </span>
              <Button
                size="sm"
                variant="secondary"
                disabled={loading}
                onClick={onNew}
              >
                Remove memory
              </Button>
            </div>
          )}
          {catalog && !memoryId && (
            <ReadPicker
              catalog={catalog}
              context={context}
              scope={scope}
              update={setCatalog}
              disabled={loading}
            />
          )}
          {error ? (
            <div role="alert" className="space-y-3 text-sm">
              <p>{error}</p>
              <Button
                variant="secondary"
                onClick={() => void execute({ kind: "open" })}
              >
                Reload
              </Button>
            </div>
          ) : catalog ? null : context && !loading ? (
            <ContextPreview
              context={context}
              eligible={!!model}
              autoRead={model?.autoReadWorkload}
              incomplete={incomplete}
            />
          ) : !id && !loading ? (
            <div className="mx-auto my-auto w-full max-w-lg py-5">
              <div className="mb-4 flex size-12 items-center justify-center rounded-2xl border border-border-primary bg-accent-dim text-accent">
                <Glyph name="assistant" size={27} />
              </div>
              <h3 className="m-0 text-xl font-semibold tracking-tight text-text-primary">
                {model ? "What are you investigating?" : "No eligible models"}
              </h3>
              <p className="mt-2 mb-5 text-sm leading-relaxed text-text-secondary">
                {model
                  ? "Describe a symptom or ask a Kubernetes question. Review what will be sent before the first request."
                  : "Ask an administrator for access to an agent and model on this cluster."}
              </p>
              {incomplete && (
                <p className="text-sm text-warning">
                  Some model permissions could not be verified.
                </p>
              )}
              {model ? (
                <div className="divide-y divide-border-subtle border-y border-border-subtle">
                  {promptOptions.map((q) => (
                    <button
                      key={q}
                      type="button"
                      className="flex w-full cursor-pointer items-center justify-between gap-3 py-3 text-left text-sm text-text-secondary hover:text-accent"
                      onClick={() => {
                        setDraft(q);
                        box.current?.focus();
                      }}
                    >
                      {q}
                      <Glyph name="arrow" size={16} />
                    </button>
                  ))}
                </div>
              ) : (
                <a
                  href="/settings/ai-preferences"
                  className="text-sm text-accent"
                >
                  Check AI preferences
                </a>
              )}
            </div>
          ) : null}
          {view?.target && (
            <p className="m-0 wrap-anywhere text-xs text-text-secondary">
              {view.intent === "review-change"
                ? "Live resource for review"
                : view.intent === "explain-selection"
                  ? "Selected pod logs"
                  : "Investigation target"}
              <span className="mt-1 block font-mono text-text-primary">
                {view.target}
              </span>
              {(view.intent === "investigate" ||
                view.intent === "review-change") &&
                view.target.startsWith("apps/v1/deployments/") &&
                ((!view.scope.tools?.includes("deployment-status") &&
                  view.intent === "investigate") ||
                  view.evidence?.some(
                    (e) =>
                      e.kind === "object" &&
                      e.target === view.target &&
                      e.incomplete,
                  )) && (
                  <span className="mt-2 block text-warning">
                    Deployment status is unavailable for this investigation.
                  </span>
                )}
            </p>
          )}
          {view && <Transcript view={view} />}
          {view?.state === "complete" && !busy && !view.temporary && (
            <>
              {view.scalePreview && (
                <ScalePreview
                  key={view.id + "." + view.jobId + "." + view.scalePreview}
                  scope={scope}
                  view={view}
                />
              )}
              {!simple &&
                (view.level ?? 0) >= 2 &&
                view.agentId === "deployment" &&
                view.workloadGrantId &&
                view.target && (
                  <WorkloadReview
                    key={view.id}
                    conversation={{
                      target: view.target,
                      grantId: view.workloadGrantId,
                      assignmentId: view.workloadAssignmentId,
                    }}
                  />
                )}
            </>
          )}
          {view?.contextOmitted === true && !busy && (
            <p role="status" className="m-0 text-sm text-text-secondary">
              Some earlier messages were not sent to the model because they
              failed data protection checks. You can still read them here.
            </p>
          )}
          {live && (
            <p className="m-0 whitespace-pre-wrap wrap-anywhere text-sm leading-relaxed">
              {live}
            </p>
          )}
          {busy && (
            <p role="status" className="m-0 text-sm text-text-secondary">
              {busy === "stream" && elapsed
                ? view?.timingV2
                  ? "Investigation authorization expired. Waiting for the final status."
                  : "Investigation time limit reached. Waiting for the final status."
                : busy === "stream"
                  ? states[phase] || "Waiting for progress…"
                  : busy === "stop"
                    ? "Stopping…"
                    : "Loading…"}
            </p>
          )}
          {view && awaitingApproval && !elapsed ? (
            <ConsentReview
              view={view}
              allow={() => void execute({ kind: "approve" }, view)}
              deny={() => void execute({ kind: "stop" }, view)}
            />
          ) : (
            view &&
            !busy && (
              <div
                role="status"
                className="flex flex-wrap items-center gap-2 text-sm text-text-secondary"
              >
                <span className="size-2 rounded-full bg-accent" />
                {view.reason === "selection_unavailable" ? (
                  unavailableLogMessage
                ) : idleExpired && view.state === "paused" ? (
                  "The resume window has ended. Start a new thread to continue."
                ) : (
                  <InvestigationStatus view={view} elapsed={elapsed} />
                )}
                {view.state === "paused" && view.canFollowUp && !expired && (
                  <Button
                    size="sm"
                    onClick={() => void execute({ kind: "resume" }, view)}
                  >
                    Resume
                  </Button>
                )}
              </div>
            )
          )}
        </div>
      </div>
      <div className="mx-auto w-full max-w-3xl px-4 pb-4 pt-2">
        {awaitingApproval && !elapsed ? null : view &&
          !busy &&
          !canAsk &&
          !(view.state === "paused" && view.canFollowUp && !expired) ? (
          <div className="flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle pt-3 text-sm text-text-secondary">
            {elapsed && view.state === "complete"
              ? "The follow-up window has ended."
              : "This thread is closed."}
            <Button variant="secondary" size="sm" onClick={onNew}>
              Start a new thread
            </Button>
          </div>
        ) : (
          <form
            className="rounded-xl border border-border-primary bg-elevated p-3 focus-within:border-accent"
            onSubmit={(e) => {
              e.preventDefault();
              void send();
            }}
          >
            <textarea
              ref={box}
              aria-label="Message"
              className="block max-h-40 min-h-14 w-full resize-y bg-transparent text-sm text-text-primary outline-none placeholder:text-text-muted"
              placeholder={id ? "Ask a follow-up…" : "Ask about your cluster…"}
              rows={2}
              disabled={loading || !canAsk}
              value={draft}
              onChange={(e) => setDraft(e.target.value)}
              onKeyDown={(e) => {
                if (
                  e.key === "Enter" &&
                  !e.shiftKey &&
                  !e.nativeEvent.isComposing
                ) {
                  e.preventDefault();
                  void send();
                }
              }}
            />
            {limit && (
              <p role="alert" className="text-xs text-warning">
                Shorten the message to 16 KiB or less.
              </p>
            )}
            <div className="mt-2 flex flex-wrap items-center justify-between gap-2 text-xs text-text-secondary">
              {!id ? (
                <label className="flex items-center gap-2">
                  <input
                    type="checkbox"
                    disabled={loading || !!memoryId}
                    checked={temporary}
                    onChange={(e) => setTemporary(e.target.checked)}
                  />{" "}
                  Temporary thread
                </label>
              ) : (
                <span>{view?.temporary ? "Temporary" : "Private history"}</span>
              )}
              {canAsk && pods.length > 0 && (
                <label className="flex items-center gap-2">
                  <input
                    type="checkbox"
                    disabled={loading}
                    checked={!!pod}
                    onChange={(e) => setPod(e.target.checked ? pods[0] : "")}
                  />{" "}
                  Include pod logs
                </label>
              )}
              <Button
                size="sm"
                type="submit"
                disabled={!canSend}
                className="ml-auto gap-2"
              >
                <Glyph name="send" size={15} />
                Send
              </Button>
            </div>
            {pod && (
              <select
                aria-label="Pod for logs"
                className="mt-2 w-full rounded-md border border-border-primary bg-surface px-2 py-1 text-xs"
                value={pod}
                onChange={(e) => setPod(e.target.value)}
              >
                {pods.map((p) => (
                  <option key={p} value={p}>
                    {p.split("/").slice(3, 5).join("/")}
                  </option>
                ))}
              </select>
            )}
          </form>
        )}
        {!id && (
          <p className="mt-2 mb-0 text-center text-xs text-text-muted">
            {temporary
              ? "Excluded from history. Cleared on expiry or sign-out."
              : simple
                ? "Private for 30 days · 100 threads across clusters. Expired events or lost access can hide older threads."
                : "Private history · Retained for 30 days"}
          </p>
        )}
      </div>
    </section>
  );
}
