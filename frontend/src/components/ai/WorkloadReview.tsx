import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type AIPlan,
  changeAPI,
  validThread,
  type WorkloadChoice,
} from "@/lib/ai-api.ts";
import { ApiError } from "@/lib/api.ts";
import {
  type PinnedScope,
  useAIScope,
  watchScope,
} from "@/src/lib/ai-session.ts";
import { AIChangeReview } from "./AIChangeReview.tsx";
import { editable, template, wizardDraft } from "./workload-draft.ts";

interface EntryProps {
  workspace?: boolean;
  wizard?: boolean;
  source?: string;
  disabled?: boolean;
}

// Keep the ordinary editor and its Apply action outside the modal. Neither
// generated YAML nor edits in this flow ever flow back to unrestricted Apply.
export function WorkloadReview(props: EntryProps) {
  const scope = useAIScope();
  if (!scope) return null;
  return <Entry key={scope.key} scope={scope} {...props} />;
}

function Entry({
  scope,
  workspace,
  wizard,
  source,
  disabled,
}: EntryProps & { scope: PinnedScope }) {
  const [open, setOpen] = useState(false);
  const [linked, setLinked] = useState("");
  const [operation, setOperation] = useState("");
  const previous = useRef("");
  useEffect(() => {
    function follow() {
      const hash = window.location.hash;
      if (workspace && validThread(hash.slice(1))) previous.current = hash;
      const [op, plan, ...extra] = hash.slice("#operation-".length).split(".");
      if (
        hash.startsWith("#operation-") &&
        !extra.length &&
        validThread(op) &&
        validThread(plan)
      ) {
        setOperation(op);
        setLinked(plan);
      } else if (
        workspace &&
        hash.startsWith("#plan-") &&
        validThread(hash.slice(6))
      ) {
        setOperation("");
        setLinked(hash.slice(6));
      } else return;
      setOpen(true);
    }
    follow();
    window.addEventListener("hashchange", follow);
    const guard = new AbortController();
    const detach = () => {
      if (location.hash.startsWith("#operation-"))
        history.replaceState(
          history.state,
          "",
          location.pathname + location.search,
        );
    };
    guard.signal.addEventListener("abort", detach);
    const stop = watchScope(scope.key, guard);
    return () => {
      window.removeEventListener("hashchange", follow);
      guard.signal.removeEventListener("abort", detach);
      stop();
    };
  }, [workspace, scope.key]);
  const close = () => {
    if (workspace || location.hash.startsWith("#operation-"))
      history.replaceState(
        history.state,
        "",
        location.pathname + location.search + previous.current,
      );
    setLinked("");
    setOperation("");
    setOpen(false);
  };
  return (
    <>
      {(!wizard || source !== undefined) && (
        <Button
          variant="secondary"
          size="sm"
          disabled={disabled}
          onClick={() => {
            previous.current =
              workspace && validThread(location.hash.slice(1))
                ? location.hash
                : "";
            setOpen(true);
          }}
        >
          Review workload
        </Button>
      )}
      {open && (
        <Composer
          key={linked + operation}
          scope={scope}
          linked={linked}
          operation={operation}
          source={source}
          workspace={workspace}
          wizard={wizard}
          close={close}
        />
      )}
    </>
  );
}

function Composer({
  scope,
  linked,
  operation,
  source,
  wizard,
  workspace,
  close,
}: EntryProps & {
  scope: PinnedScope;
  linked: string;
  operation: string;
  close: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [yaml, setYaml] = useState(source ?? "");
  const [choices, setChoices] = useState<WorkloadChoice[]>();
  const [incomplete, setIncomplete] = useState(false);
  const [index, setIndex] = useState(0);
  const selection = useRef<WorkloadChoice | undefined>(undefined);
  const wizardSource = useRef(wizard ? source : undefined);
  const [adapted, setAdapted] = useState(false);
  const [includeService, setService] = useState(false);
  const [plan, setPlan] = useState<AIPlan>();
  const [id, setId] = useState(linked);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [replace, setReplace] = useState(false);
  const [attempt, reload] = useState(0);
  const choice = choices?.[index];
  const workload = choice?.workload;
  const request = useRef<AbortController | null>(null);
  useEffect(() => {
    const modal = dialog.current;
    modal?.showModal();
    return () => modal?.close();
  }, []);
  useEffect(() => {
    const guard = new AbortController();
    const stop = watchScope(scope.key, guard);
    request.current = guard;
    if (!id) {
      if (attempt > 0) dialog.current?.scrollTo(0, 0);
      setError("");
      changeAPI(scope.clusterId, guard.signal)
        .choices()
        .then((result) => {
          if (guard.signal.aborted) return;
          if (result.generation !== scope.generation) throw new Error();
          setChoices(result.choices);
          setIncomplete(result.incomplete);
          const prior = selection.current;
          let selected = prior
            ? result.choices.findIndex(
                (c) =>
                  c.grantId === prior.grantId &&
                  c.assignmentId === prior.assignmentId,
              )
            : 0;
          if (wizardSource.current && result.choices.length) {
            for (const [i, c] of result.choices.entries()) {
              const draft = wizardDraft(wizardSource.current, c.workload);
              if (!draft) continue;
              selected = i;
              setYaml(draft);
              setAdapted(true);
              break;
            }
            wizardSource.current = undefined;
          }
          setIndex(selected);
          if (selected >= 0) selection.current = result.choices[selected];
          setService(false);
        })
        .catch(() => {
          if (!guard.signal.aborted)
            setError(
              "Could not load workload access. Check your session and cluster.",
            );
        });
    }
    return stop;
  }, [scope.key, scope.clusterId, scope.generation, id, attempt]);
  function locate(next: string, op?: string) {
    if (workspace || op || location.hash.startsWith("#operation-"))
      history.replaceState(
        history.state,
        "",
        location.pathname +
          location.search +
          (op
            ? `#operation-${op}.${next}`
            : workspace && next
              ? `#plan-${next}`
              : ""),
      );
  }
  function show(next: string) {
    locate(next);
    dialog.current?.scrollTo(0, 0);
    setId(next);
  }
  function edit(saved?: AIPlan) {
    if (!yaml && saved) setYaml(editable(saved));
    setPlan(undefined);
    setChoices(undefined);
    show("");
  }
  async function preview() {
    const signal = request.current?.signal;
    if (!choice || !signal || signal.aborted || busy || !yaml.trim()) return;
    setBusy(true);
    setError("");
    try {
      const next = await changeAPI(scope.clusterId, signal).preview(
        choice,
        scope.generation,
        yaml,
      );
      if (signal.aborted) return;
      if (
        next.clusterId !== scope.clusterId ||
        next.generation !== scope.generation ||
        !validThread(next.id)
      )
        throw new Error();
      setPlan(next);
      show(next.id);
    } catch (err) {
      if (signal.aborted) return;
      const status = err instanceof ApiError ? err.status : 0;
      setError(
        status === 507
          ? "AI content quota reached. Free retained content or contact an administrator."
          : status === 400
            ? "Check the manifest against the workload limits. Only one Deployment and its optional ClusterIP Service are supported."
            : status === 403
              ? "Your access no longer permits this preview."
              : status === 409
                ? "The target or policy changed. Reload the available workloads."
                : "Preview unavailable. Check the cluster and try again.",
      );
    } finally {
      if (!signal.aborted) setBusy(false);
    }
  }
  function generate() {
    if (!workload) return;
    setYaml(template(workload, includeService));
    setAdapted(false);
    setReplace(false);
    setError("");
  }
  return (
    <dialog
      ref={dialog}
      aria-label="Workload review"
      onCancel={(e) => {
        e.preventDefault();
        if (!id && !busy) close();
      }}
      className="m-auto max-h-[90dvh] w-[min(64rem,95vw)] overflow-y-auto rounded-xl border border-border-primary bg-base p-0 text-text-primary shadow-2xl backdrop:bg-black/60"
    >
      {id ? (
        <AIChangeReview
          key={id}
          initialPlan={plan}
          planID={id}
          recoverOperation={operation}
          onSubmitting={(op) => locate(id, op)}
          onComplete={() => dialog.current?.scrollTo(0, 0)}
          onEdit={edit}
          onStartOver={() => {
            wizardSource.current = undefined;
            setYaml("");
            setAdapted(false);
            edit();
          }}
          onDismiss={close}
        />
      ) : (
        <div className="space-y-4 p-4 sm:p-6">
          <header className="flex items-start justify-between gap-3">
            <div>
              <h2 className="m-0 text-lg font-semibold">Review workload</h2>
              <p className="mt-1 mb-0 text-sm text-text-secondary">
                Cluster <strong>{scope.clusterId}</strong> · Preview only.
                Nothing changes until you approve.
              </p>
            </div>
            <Button variant="ghost" size="sm" onClick={close} disabled={busy}>
              Cancel
            </Button>
          </header>
          {!choices && !error && <p role="status">Loading workload access…</p>}
          {choices?.length === 0 && (
            <p role="status">
              No workloads available. An administrator must grant deployment
              access for this cluster.
            </p>
          )}
          {incomplete && (
            <p role="status" className="text-sm text-warning">
              Only part of the workload list could be checked.
            </p>
          )}
          {!!choices?.length && (
            <>
              <fieldset
                disabled={busy}
                className="m-0 min-w-0 space-y-3 rounded-lg border border-border-subtle bg-surface p-4 text-sm"
              >
                <label className="block font-medium">
                  Authorized workload
                  <select
                    className="mt-1.5 block w-full rounded-md border border-border-primary bg-base px-3 py-2"
                    value={index}
                    onChange={(e) => {
                      selection.current = choices[Number(e.target.value)];
                      setIndex(Number(e.target.value));
                      setService(false);
                      setReplace(false);
                      setError("");
                    }}
                  >
                    {index < 0 && (
                      <option disabled value={-1}>
                        Access changed. Select a workload.
                      </option>
                    )}
                    {choices.map((c, i) => (
                      <option key={`${c.grantId}:${c.assignmentId}`} value={i}>
                        {c.workload.namespace} / {c.workload.deployment} ·{" "}
                        {c.model} ·{" "}
                        {c.level === 3
                          ? "Approval subject to checks"
                          : "Advice only"}
                      </option>
                    ))}
                  </select>
                </label>
                {workload && (
                  <>
                    <p className="m-0 text-xs text-text-secondary">
                      Up to {workload.maxReplicas} replicas ·{" "}
                      {workload.maxCpuMillis}m CPU ·{" "}
                      {Math.floor(workload.maxMemoryBytes / 1048576)} MiB memory
                      · Service account {workload.serviceAccount}
                    </p>
                    <details className="text-xs text-text-secondary">
                      <summary className="cursor-pointer text-accent">
                        Allowed images and ports
                      </summary>
                      <p className="wrap-anywhere">
                        {workload.images.join(", ")}
                      </p>
                      TCP {workload.ports.join(", ")}
                    </details>
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      {workload.service && (
                        <label className="flex items-center gap-2">
                          <input
                            type="checkbox"
                            checked={includeService}
                            onChange={(e) => setService(e.target.checked)}
                          />
                          Include Service {workload.service} in template
                        </label>
                      )}
                      <Button
                        size="sm"
                        variant="secondary"
                        onClick={() =>
                          yaml.trim() ? setReplace(true) : generate()
                        }
                      >
                        Generate Deployment
                      </Button>
                    </div>
                    {replace && (
                      <div className="flex flex-wrap items-center gap-2">
                        <span>
                          Replace the draft with a template using the first
                          allowed image and port?
                        </span>
                        <Button size="sm" onClick={generate}>
                          Replace draft
                        </Button>
                        <Button
                          size="sm"
                          variant="ghost"
                          onClick={() => setReplace(false)}
                        >
                          Keep draft
                        </Button>
                      </div>
                    )}
                  </>
                )}
              </fieldset>
              {wizard && (
                <p className="text-xs text-text-secondary">
                  {adapted
                    ? "The wizard copy uses the workload selector and service account, disables token mounting and fills missing resource values. Check the draft before preview."
                    : "This is a separate draft. Check the selector, service account and resource limits against the workload policy."}
                </p>
              )}
              <label className="block text-sm font-medium">
                Workload YAML
                <textarea
                  spellCheck={false}
                  value={yaml}
                  disabled={busy}
                  onChange={(e) => {
                    setYaml(e.target.value);
                    setReplace(false);
                    setError("");
                  }}
                  placeholder="Generate a Deployment or paste a manifest"
                  className="mt-2 block h-[min(37dvh,26rem)] w-full resize-y rounded-lg border border-border-primary bg-surface p-3 font-mono text-xs leading-5"
                />
              </label>
              <p className="m-0 text-xs text-text-secondary">
                Templates use your workload policy. The preview goes to
                k8sCenter and Kubernetes, without a model request. Do not
                include secrets.
              </p>
            </>
          )}
          {error && (
            <div
              role="alert"
              className="flex flex-wrap items-center gap-2 text-sm text-warning"
            >
              {error}
              <Button
                size="sm"
                variant="secondary"
                onClick={() => {
                  setChoices(undefined);
                  reload((n) => n + 1);
                }}
              >
                Reload workloads
              </Button>
            </div>
          )}
          {choice && (
            <div className="flex justify-end">
              <Button
                loading={busy}
                disabled={!yaml.trim() || busy || replace}
                onClick={preview}
              >
                Preview change
              </Button>
            </div>
          )}
        </div>
      )}
    </dialog>
  );
}
