import {
  useCallback,
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
} from "react";
import { flushSync } from "react-dom";
import {
  builtinAgentName,
  type EligibleModel,
  type Investigation,
  investigationAPI,
  type ModelCatalog,
  type ModelChoice,
  modelCatalog,
  type ThreadScope,
  validThread,
} from "@/lib/ai-api.ts";
import { AICursorExpired, followAI, sessionKey } from "@/lib/ai-stream.ts";
import { ApiError, onAccessTokenChange } from "@/lib/api.ts";
import { useAuth as authSignals } from "@/lib/auth.ts";
import {
  clusterEpoch,
  currentTarget,
  selectedCluster,
  selectedClusterGeneration,
  UNKNOWN_GENERATION,
} from "@/lib/cluster.ts";
import {
  type AIContext,
  logSelectionUnavailable,
  unavailableLogMessage,
} from "./ai-context.ts";
import { effect } from "./signals.ts";
import { useSignalValue } from "./use-signal-value.ts";

export interface PinnedScope {
  key: string;
  clusterId: string;
  generation: string;
}
function capture(): PinnedScope | null {
  const user = authSignals().user.value;
  const session = sessionKey();
  const { clusterId, generation, epoch } = currentTarget();
  if (
    !user?.aiEnabled ||
    !session ||
    !generation ||
    generation === UNKNOWN_GENERATION
  )
    return null;
  return {
    clusterId,
    generation,
    key: JSON.stringify([
      session,
      clusterId,
      generation,
      epoch,
      user.kubernetesUsername,
      user.kubernetesGroups,
      user.roles,
    ]),
  };
}

// A new identity or registration remounts the entire private subtree.
// Do not put drafts, message data or session identifiers in web storage.
export function useAIScope({ reloadOnRestore = false } = {}) {
  const user = useSignalValue(authSignals().user);
  const [invalidated, invalidate] = useState(false);
  const [suspended, setSuspended] = useState(false);
  useSignalValue(selectedCluster);
  useSignalValue(selectedClusterGeneration);
  useSignalValue(clusterEpoch);
  const sid = useSyncExternalStore(
    onAccessTokenChange,
    sessionKey,
    () => undefined,
  );
  const enabled = !!user?.aiEnabled && !!sid;
  useEffect(() => {
    if (!enabled) return;
    // The session cookie is shared by tabs. Never reuse an idle view after
    // another tab signs out, or after restoration from the back/forward cache.
    const clear = () => invalidate(true);
    const transition = (event: PageTransitionEvent) => {
      if (!event.persisted) return;
      // Drop the private subtree before caching. Only /ai reloads its
      // session. On other pages the panel reopens empty and fetches fresh
      // authorized settings without discarding unrelated unsaved work.
      flushSync(() => setSuspended(true));
      if (event.type !== "pageshow") return;
      if (reloadOnRestore) window.location.reload();
      else setSuspended(false);
    };
    window.addEventListener("pagehide", transition);
    window.addEventListener("pageshow", transition);
    let channel: BroadcastChannel | undefined;
    try {
      channel = new window.BroadcastChannel("kc:sign-out");
      channel.onmessage = clear;
    } catch {
      // Local token and cluster changes are still observed.
    }
    return () => {
      channel?.close();
      window.removeEventListener("pagehide", transition);
      window.removeEventListener("pageshow", transition);
    };
  }, [enabled, reloadOnRestore]);
  return enabled && !invalidated && !suspended ? capture() : null;
}

// Cancel before the next render, including during automatic token refresh.
export function watchScope(key: string, controller: AbortController) {
  const check = (): undefined => {
    if (capture()?.key !== key) controller.abort();
  };
  const off = effect(check);
  const unsubscribe = onAccessTokenChange(check);
  return () => {
    off();
    unsubscribe();
    controller.abort();
  };
}

export function eligiblePods(
  s: Pick<
    ThreadScope,
    "namespaces" | "tools" | "fields" | "targets" | "profile"
  >,
  level?: number,
) {
  if (
    !level ||
    level < 1 ||
    !["balanced", "extended"].includes(s.profile) ||
    !s.tools?.includes("logs") ||
    !s.fields?.includes("logs")
  )
    return [];
  return s.targets.filter(
    (pin) =>
      /^core\/v1\/pods\/[^/]+\/[^/]+\/[^/]+$/.test(pin) &&
      s.namespaces.includes(pin.split("/")[3]),
  );
}

// Recognize a small set of section headings. No HTML, Markdown rendering,
// links, or image requests, including for text obtained from a cluster.
export function parseAnswer(text: string) {
  const parts: { title: string; body: string }[] = [];
  let title = "Analysis";
  let lines: string[] = [];
  const finish = () => {
    const body = lines.join("\n").trim();
    if (body) parts.push({ title, body });
    lines = [];
  };
  for (const line of text.split(/\r?\n/)) {
    const match = line
      .trim()
      .match(
        /^(?:#{1,5}\s+)?(?:\*\*)?(facts|checked facts|hypotheses|unknowns|missing sources|next steps|next checks)(?:\*\*)?(?::(?:\*\*)?\s*(.*))?$/i,
      );
    if (!match) {
      lines.push(line);
      continue;
    }
    finish();
    title = match[1][0].toUpperCase() + match[1].slice(1).toLowerCase();
    if (match[2]) lines.push(match[2]);
  }
  finish();
  return parts;
}
export function assistantError(err: unknown) {
  if (err instanceof ApiError) {
    if (err.reason === "ai_thread_quota")
      return "History is full. You can keep 100 private threads across clusters. Delete a thread or choose Temporary thread and send again.";
    if (err.reason === "model_conflict")
      return "Model access changed. Reload and check the destination before sending.";
    if (err.reason === "ai_content_quota")
      return "AI content quota reached. Free retained content or contact an administrator.";
    if (err.reason === "budget_exceeded")
      return "AI budget exhausted. Check usage before trying again.";
    switch (err.status) {
      case 400:
        return "This request was rejected. Check the question and selected data.";
      case 401:
      case 403:
        return "Access denied. Check your session and AI permissions.";
      case 404:
        return "This investigation or one of its sources is no longer accessible.";
      case 409:
        return "The investigation changed. Reload it before continuing.";
      case 429:
        return "Request limit reached. Wait a moment before trying again.";
    }
  }
  return typeof navigator !== "undefined" && navigator.onLine === false
    ? "You are offline. Reconnect to continue."
    : "AI is unavailable. Check the connection and reload.";
}

export function agentName(id: string) {
  if (validThread(id)) return `Agent ${id.slice(0, 8)}`;
  return builtinAgentName(id) ?? id;
}

// Approval is bound to both the reviewed preview and the authorization.
// Active time is paused here, even if an earlier deadline has passed.
export function approvalDeadline(scopeExpiry: string, previewExpiry?: string) {
  const scope = Date.parse(scopeExpiry);
  return previewExpiry === undefined
    ? scope
    : Math.min(scope, Date.parse(previewExpiry));
}

type Action =
  | {
      kind: "read";
      model: ModelChoice;
      defaultRevision: number;
      context?: AIContext;
      temporary: boolean;
      message: string;
    }
  | { kind: "open" | "approve" | "stop" | "resume" }
  | { kind: "message"; message: string; pod?: string }
  | {
      kind: "create";
      memoryId?: string;
      context?: AIContext;
      model: EligibleModel;
      message: string;
      temporary: boolean;
    };

// Mount with a fresh key for each selected thread. One controller owns the
// current request and its stream. Stop can interrupt both without waiting.
export function useInvestigation(
  pin: PinnedScope,
  id: string | undefined,
  onCreated: (id: string, temporary: boolean) => void,
  context?: AIContext,
) {
  const { key, clusterId, generation } = pin;
  const [view, setView] = useState<Investigation>();
  const [models, setModels] = useState<EligibleModel[]>([]);
  const [catalog, setCatalog] = useState<ModelCatalog>();
  const [incomplete, setIncomplete] = useState(false);
  const [busy, setBusy] = useState<string>("open");
  const [error, setError] = useState("");
  const [live, setLive] = useState("");
  const [phase, setPhase] = useState("");
  const [resumedAt, setResumedAt] = useState<number>();
  const active = useRef<AbortController | null>(null);
  const position = useRef({ sequence: 0, cursor: "" });
  const release = useRef<() => void>(() => {});
  const execute = useCallback(
    async (action: Action, reviewed?: Investigation) => {
      if (capture()?.key !== key || (active.current && action.kind !== "stop"))
        return false;
      release.current();
      const controller = new AbortController();
      active.current = controller;
      const { signal } = controller;
      release.current = watchScope(key, controller);
      const api = investigationAPI(clusterId, signal);
      setBusy(action.kind);
      setLive("");
      setPhase("");
      setResumedAt(undefined);
      setError("");
      const publish = (v: Investigation) => {
        signal.throwIfAborted();
        if (
          v.id !== id ||
          !validThread(v.jobId) ||
          v.scope?.clusterId !== clusterId ||
          v.scope.generation !== generation
        )
          throw new ApiError(403, 403, "Investigation scope changed");
        setView(v);
      };
      let snapshot = reviewed;
      let delivery: "idle" | "posting" | "streaming" = "idle";
      try {
        signal.throwIfAborted();
        if (!id) {
          if (action.kind === "read") {
            delivery = "posting";
            const result = await api.startRead(
              action.model,
              action.defaultRevision,
              action.message,
              action.temporary,
              action.context,
            );
            signal.throwIfAborted();
            if (!validThread(result.id)) throw Error("Invalid investigation");
            onCreated(result.id, action.temporary);
          } else if (action.kind === "create") {
            if (
              action.context?.intent === "explain-selection" &&
              logSelectionUnavailable(action.context.target.since ?? "")
            ) {
              setError(unavailableLogMessage);
              return false;
            }
            // The backend may have dispatched before the creation response arrives.
            if (
              action.model.autoReadWorkload &&
              action.context?.intent === "investigate" &&
              !action.memoryId
            )
              delivery = "posting";
            const result = await api.start(
              action.model,
              action.message,
              action.temporary,
              action.context,
              action.memoryId,
            );
            signal.throwIfAborted();
            if (!validThread(result.id))
              throw new Error("Invalid investigation");
            onCreated(result.id, action.temporary);
          } else {
            setModels([]);
            setCatalog(undefined);
            const choices = await modelCatalog(clusterId, signal);
            if (!choices.governed) {
              setCatalog(choices);
              return true;
            }
            const settings = await api.models(context);
            signal.throwIfAborted();
            setModels(
              (settings.models ?? []).filter(
                (m) =>
                  Date.parse(m.expiresAt) > Date.now() &&
                  ["prompt", "instructions", "output"].every((f) =>
                    m.fields?.includes(f),
                  ),
              ),
            );
            setIncomplete(settings.incomplete);
          }
          return true;
        }
        switch (action.kind) {
          case "open":
            snapshot = await api.detail(id);
            publish(snapshot);
            if (!["queued", "collecting", "running"].includes(snapshot.state))
              return true;
            setPhase(snapshot.state);
            break;
          case "message":
            if (reviewed?.id !== id) return false;
            delivery = "posting";
            await api.message(reviewed, action.message, action.pod);
            break;
          case "resume":
            if (reviewed?.id !== id) return false;
            delivery = "posting";
            await api.resume(reviewed);
            break;
          case "approve":
            if (
              !reviewed?.digest ||
              !reviewed.preview ||
              reviewed.id !== id ||
              !(
                approvalDeadline(
                  reviewed.scope.expiresAt,
                  reviewed.approvalExpiresAt,
                ) > Date.now()
              )
            )
              throw new ApiError(409, 409, "Preview expired");
            delivery = "posting";
            await api.approve(reviewed);
            break;
          case "stop":
            await api.stop(id);
            signal.throwIfAborted();
            // A temporary thread may already be gone when Stop interrupts
            // the first detail request. The caller resets the empty view.
            if (!reviewed) return true;
            if (reviewed.temporary)
              setView({
                ...reviewed,
                state: "canceled",
                messages: [],
                evidence: [],
                digest: undefined,
                preview: undefined,
                canFollowUp: false,
              });
            else publish(await api.detail(id));
            return true;
          default:
            return false;
        }
        signal.throwIfAborted();
        // The stream carries state changes but no deadlines. Estimate from
        // the acknowledged POST until fresh detail replaces the paused view.
        if (delivery === "posting" && snapshot?.timingV2)
          setResumedAt(Date.now());
        setBusy("stream");
        delivery = "streaming";
        const start = position.current;
        // Opening a previously active thread can replay past turns. Never
        // append old text to a newer conversation. Detail replaces the replay.
        const showDeltas =
          start.sequence > 0 ||
          !snapshot?.messages?.some((m) => m.role === "assistant");
        // A citation carries IDs only. Fetch one authorized snapshot while the
        // model is working. A late response must never replace terminal detail.
        let requestedFacts = false;
        const progress = new AbortController();
        const watching = AbortSignal.any([signal, progress.signal]);
        try {
          await followAI(
            id,
            start.sequence,
            watching,
            (event) => {
              if (signal.aborted || event.jobId !== snapshot?.jobId)
                throw new ApiError(403, 403, "Job changed");
              position.current = {
                sequence: event.sequence,
                cursor: event.cursor,
              };
              if (event.kind === "delta" && showDeltas)
                setLive((text) => text + event.payload.text);
              if (event.kind === "state") setPhase(event.payload.state);
              if (
                event.kind === "citation" &&
                snapshot?.scope.simple &&
                !requestedFacts
              ) {
                requestedFacts = true;
                void investigationAPI(clusterId, watching)
                  .detail(id)
                  .then((fresh) => {
                    if (watching.aborted) return;
                    if (fresh.jobId !== event.jobId)
                      throw new ApiError(403, 403, "Job changed");
                    if (fresh.state === "running") publish(fresh);
                  })
                  .catch((e) => {
                    if (!watching.aborted) progress.abort(e);
                  });
              }
            },
            start.cursor || undefined,
          );
        } catch (e) {
          if (!(e instanceof AICursorExpired)) throw e;
          position.current = { sequence: 0, cursor: "" };
          publish(e.detail as unknown as Investigation);
          return true;
        } finally {
          progress.abort();
        }
        publish(await api.detail(id));
        return true;
      } catch (e) {
        if (!signal.aborted) {
          // A POST can reach the server even if its response never arrives.
          // Once streaming, a failed read cannot rule out an earlier transfer.
          const rejected =
            e instanceof ApiError &&
            ((e.status >= 400 && e.status < 500 && e.status !== 408) ||
              (e.status === 507 && e.reason === "ai_thread_quota"));
          let message = assistantError(e);
          if (
            delivery === "streaming" ||
            (delivery === "posting" && !rejected)
          ) {
            message = `The final result is unconfirmed. Check usage before sending again. ${message}`;
            if (Date.parse(snapshot?.scope.expiresAt ?? "") <= Date.now())
              message = snapshot?.timingV2
                ? `Investigation authorization expired. ${message}`
                : `Investigation time limit reached. ${message}`;
          }
          setError(message);
          if (id) setView(undefined);
        }
        return false;
      } finally {
        if (active.current === controller) {
          active.current = null;
          release.current();
          setBusy("");
          setLive("");
        }
      }
    },
    [id, key, clusterId, generation, onCreated, context],
  );
  useEffect(() => {
    void execute({ kind: "open" });
    return () => {
      active.current = null;
      release.current();
    };
  }, [execute]);
  return {
    view,
    models,
    catalog,
    setCatalog,
    incomplete,
    busy,
    error,
    live,
    phase,
    execute,
    resumedAt: busy === "stream" ? resumedAt : undefined,
  };
}
