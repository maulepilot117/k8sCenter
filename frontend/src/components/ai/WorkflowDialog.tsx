import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { validThread } from "@/lib/ai-api.ts";
import { ApiError } from "@/lib/api.ts";
import { WIZARD_INPUT_CLASS as field } from "@/lib/wizard-constants.ts";
import type { PinnedScope } from "@/src/lib/ai-session.ts";
import type { Values } from "./remote-tools.ts";
import {
  actions,
  caption,
  hint,
  sectionTitle,
  ToolConfirmation,
  ToolData,
} from "./ToolControls.tsx";
import { WorkflowPages } from "./WorkflowPages.tsx";
import {
  exhaustedBudget,
  type Revision,
  revisionPath,
  type Step,
  useWorkflowRequest,
  type WorkflowRun,
} from "./workflow.ts";

export default function WorkflowDialog({
  scope,
  close,
}: {
  scope: PinnedScope;
  close: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const node = dialog.current;
    node?.showModal();
    const hide = () => {
      if (document.hidden) close();
    };
    document.addEventListener("visibilitychange", hide);
    return () => {
      document.removeEventListener("visibilitychange", hide);
      node?.close();
    };
  }, [close]);
  return (
    <dialog
      ref={dialog}
      aria-labelledby="workflow-heading"
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      className="m-auto max-h-[90dvh] w-[min(40rem,95vw)] overflow-y-auto rounded-xl border border-border-primary bg-base p-0 text-text-primary shadow-2xl backdrop:bg-black/60"
    >
      <header className="sticky top-0 z-10 flex items-center justify-between gap-3 border-b border-border-subtle bg-surface px-5 py-4">
        <div className="min-w-0">
          <div className="mb-1 truncate text-xs text-text-secondary">
            {scope.clusterId}
          </div>
          <h2
            id="workflow-heading"
            className="m-0 text-lg font-semibold tracking-tight"
          >
            Workflows
          </h2>
        </div>
        <Button
          size="sm"
          variant="secondary"
          aria-label="Close workflows"
          onClick={close}
        >
          Close
        </Button>
      </header>
      <Picker scope={scope} />
    </dialog>
  );
}

const metadata = (r: WorkflowRun) => ({
  ...r,
  results:
    r.results?.map(({ step, toolId, digest }) => ({ step, toolId, digest })) ??
    null,
});
// The standalone page shares the dialog's review and consent flow. Discard
// private results and pending previews on tab hide just as closing the dialog does.
export function WorkflowPage({ scope }: { scope: PinnedScope }) {
  const [hidden, setHidden] = useState(true);
  useEffect(() => {
    const update = () => setHidden(document.hidden);
    document.addEventListener("visibilitychange", update);
    update();
    return () => document.removeEventListener("visibilitychange", update);
  }, []);
  return hidden ? null : <Picker scope={scope} />;
}

function Picker({ scope }: { scope: PinnedScope }) {
  const { run, busy, error, clearError } = useWorkflowRequest(scope);
  const [rows, setRows] = useState<Revision[]>([]);
  const [history, setHistory] = useState<WorkflowRun[]>([]);
  const [page, setPage] = useState(0);
  const [offset, setOffset] = useState(0);
  const [selection, setSelection] = useState("");
  const [active, setActive] = useState<WorkflowRun>();
  const [manage, setManage] = useState(false);
  const [insufficient, setInsufficient] = useState(false);
  const [preview, setPreview] = useState<Preview>();
  const [cancel, setCancel] = useState(false);
  const [notice, setNotice] = useState("");
  const focus = useRef<HTMLHeadingElement>(null);
  const selected = rows.find((r) => r.id === selection) ?? rows[0];
  const reviewed = rows.find(
    (r) => r.id === active?.workflowId && r.version === active.version,
  );
  const invoking = busy === "invoke";
  const canPause = active?.state === "ready" || active?.state === "running";
  const canCancel = canPause || active?.state === "paused";
  const next = active && reviewed?.steps[active.next];
  const exhausted =
    insufficient ||
    (active &&
      next &&
      (active.state === "ready" || active.state === "paused") &&
      next.timeout > active.budget - active.spent);

  useEffect(() => {
    void run("load", async (request) => {
      const [versions, runs] = await Promise.all([
        request<Revision[]>("workflows?offset=0"),
        request<WorkflowRun[]>("workflow-runs?offset=0"),
      ]);
      setRows((versions ?? []).filter((r) => r.state === "active"));
      setHistory((runs ?? []).map(metadata));
    });
  }, [run]);
  useEffect(() => {
    if (!active) return;
    if (preview || !busy) focus.current?.focus();
    const timer = window.setTimeout(
      () => {
        setPreview(undefined);
        setCancel(false);
        if (Date.parse(active.expiresAt) <= Date.now()) {
          setActive(undefined);
          setNotice("Run expired. Refresh history to check its status.");
        } else setNotice("Preview expired. Review the step again.");
      },
      Math.min(
        Date.parse(preview?.expiresAt ?? active.expiresAt),
        Date.parse(active.expiresAt),
      ) - Date.now(),
    );
    return () => window.clearTimeout(timer);
  }, [active, preview, busy]);

  function clear() {
    setCancel(false);
    setNotice("");
    setPreview(undefined);
  }
  function refresh(workflows: number, historyPage: number) {
    clear();
    setActive(undefined);
    void run(
      "refresh",
      async (request) => {
        const [versions, runs] = await Promise.all([
          request<Revision[]>(`workflows?offset=${workflows}`),
          request<WorkflowRun[]>(`workflow-runs?offset=${historyPage}`),
        ]);
        setRows((versions ?? []).filter((r) => r.state === "active"));
        setHistory((runs ?? []).map(metadata));
        setPage(workflows);
        setOffset(historyPage);
      },
      () => {
        setRows([]);
        setHistory([]);
      },
    );
  }

  function show(
    data: WorkflowRun,
    expected: { id?: string; workflowId: string; version: number },
  ) {
    if (
      !validThread(data.id) ||
      (expected.id && data.id !== expected.id) ||
      data.workflowId !== expected.workflowId ||
      data.version !== expected.version ||
      !Number.isSafeInteger(data.epoch) ||
      !Number.isSafeInteger(data.next) ||
      !(Date.parse(data.expiresAt) > Date.now()) ||
      data.results?.some((r) => r.output !== undefined && !typed(r.output))
    )
      throw new ApiError(409, 409);
    setCancel(false);
    setManage(false);
    setInsufficient(false);
    setActive(data);
    setHistory((old) =>
      old.some((r) => r.id === data.id)
        ? old.map((r) => (r.id === data.id ? metadata(data) : r))
        : old,
    );
  }
  function start(revision: Revision) {
    clear();
    setActive(undefined);
    void run("start", async (request) => {
      const data = await request<WorkflowRun>(
        `workflows/${revisionPath(revision)}/start`,
        {},
      );
      show(data, { workflowId: revision.id, version: revision.version });
    });
  }
  function open(row: WorkflowRun) {
    clear();
    setActive(undefined);
    void run("open", async (request) => {
      if (!validThread(row.id)) throw new ApiError(409, 409);
      show(await request<WorkflowRun>(`workflow-runs/${row.id}`), row);
    });
  }

  function act(action: "pause" | "resume" | "cancel" | "preview" | "invoke") {
    if (!active) return;
    const path = `workflow-runs/${active.id}`;
    clear();
    void run(
      action,
      async (request) => {
        const { epoch } = active;
        if (action === "preview") {
          const response = await request<Preview>(`${path}/preview`, { epoch });
          if (!matches(response, active, reviewed))
            throw new ApiError(409, 409);
          setPreview(response);
          return;
        }
        if (
          action === "invoke" &&
          (!preview || !matches(preview, active, reviewed))
        )
          throw new ApiError(409, 409);
        const payload =
          action === "invoke"
            ? {
                epoch,
                nonce: preview?.nonce,
                digest: preview?.digest,
                consent: true,
              }
            : { epoch };
        let updated: WorkflowRun;
        try {
          updated = await request<WorkflowRun>(`${path}/${action}`, payload);
        } catch (err) {
          // A claim increments the epoch. Retry the control once only
          // if that same step is now running at the very next epoch.
          if (
            !invoking ||
            (action !== "pause" && action !== "cancel") ||
            !(err instanceof ApiError && err.status === 409)
          )
            throw err;
          const current = await request<WorkflowRun>(path);
          if (
            current.id !== active.id ||
            current.workflowId !== active.workflowId ||
            current.version !== active.version ||
            current.next !== active.next ||
            current.state !== "running" ||
            !Number.isSafeInteger(current.epoch) ||
            current.epoch !== epoch + 1
          )
            throw err;
          updated = await request<WorkflowRun>(`${path}/${action}`, {
            epoch: current.epoch,
          });
        }
        if (action === "resume" && updated.next > 0)
          show(await request<WorkflowRun>(path), active);
        else show(updated, active);
      },
      (err) => {
        if (invoking) {
          setActive(undefined);
          clearError();
          setNotice(
            `Could not confirm the ${action} request. The step may still be running. Refresh history to check its status.`,
          );
        } else if (err instanceof ApiError && err.status === 422) {
          setActive(metadata(active));
          setInsufficient(true);
        } else setActive(undefined);
      },
    );
  }

  return (
    <div className="space-y-4 wrap-anywhere p-4 text-sm sm:p-5">
      {!active && (
        <fieldset disabled={!!busy} className="min-w-0 space-y-3">
          <p className={hint}>
            Set up each credential in Remote tools first. Starting a run makes
            no remote calls. Review and send each step individually. Results
            stay out of chats and expire with the run.
          </p>
          {!busy && !error && !selected && (
            <p role="status">
              {page
                ? "No older workflows."
                : "No workflows available for this account."}
            </p>
          )}
          {selected && (
            <>
              <label className={caption}>
                Workflow
                <select
                  className={field}
                  value={selected.id}
                  onChange={(e) => setSelection(e.target.value)}
                >
                  {rows.map((r) => (
                    <option key={r.id} value={r.id}>
                      {r.id} v{r.version}
                    </option>
                  ))}
                </select>
              </label>
              <p className={hint}>
                {selected.steps.length}{" "}
                {selected.steps.length === 1 ? "step" : "steps"} ·{" "}
                {selected.budget}s budget
              </p>
              {selected.steps.map((s, i) => (
                <details key={s.id}>
                  <summary className="cursor-pointer">
                    {i + 1}. {s.id} · {s.timeout}s
                  </summary>
                  <p className={hint}>
                    Tool {s.toolId} · SHA-256 {s.digest}
                  </p>
                  <ToolData data={s.inputs} />
                </details>
              ))}
              <Button onClick={() => start(selected)}>Start run</Button>
            </>
          )}
          <WorkflowPages
            label="Workflow pages"
            offset={page}
            count={rows.length}
            load={(next) => refresh(next, offset)}
          />
        </fieldset>
      )}
      {busy && (
        <p role="status" className={hint}>
          {invoking ? "Sending step…" : "Updating workflows…"}
        </p>
      )}
      {(error || notice) && (
        <p role="alert" className="text-warning">
          {error || notice}
        </p>
      )}
      {active && (
        <section className="space-y-3">
          <h3
            ref={preview ? undefined : focus}
            tabIndex={-1}
            className={sectionTitle}
          >
            {active.workflowId} v{active.version} · {active.state}
          </h3>
          <p className={hint}>
            Run {active.id} · {active.spent}/{active.budget}s used · Expires{" "}
            {new Date(active.expiresAt).toLocaleTimeString()}
          </p>
          {active.results?.map((r) => (
            <div className="space-y-1" key={r.step}>
              <strong>{r.step}</strong>
              {r.output && <ToolData data={r.output} />}
              <details>
                <summary className="cursor-pointer text-xs text-text-secondary">
                  Step lineage
                </summary>
                <p className={hint}>
                  Tool {r.toolId} · SHA-256 {r.digest}
                </p>
              </details>
            </div>
          ))}
          {exhausted && !insufficient && (
            <p className="text-warning" role="alert">
              {exhaustedBudget}
            </p>
          )}
          {active.state === "ready" && !invoking && !manage && !exhausted && (
            <p className={hint}>
              Next · Step {active.next + 1} {reviewed?.steps[active.next]?.id}
            </p>
          )}
          {preview && (
            <section className="space-y-3 rounded-lg border border-accent bg-surface p-4">
              <h4 ref={focus} tabIndex={-1} className={sectionTitle}>
                Review {preview.step}
              </h4>
              <p>
                Send these values to <strong>{preview.name}</strong> at{" "}
                <code>{preview.endpoint}</code> using your saved credential?
              </p>
              <ToolData data={preview.arguments} />
              <p className={hint}>
                Tool {preview.definition.toolId} · SHA-256{" "}
                {preview.definition.digest}
              </p>
              <p className={hint}>
                Timeout {preview.definition.timeout}s · Preview expires{" "}
                {new Date(preview.expiresAt).toLocaleTimeString()}
              </p>
              <div className={actions}>
                <Button disabled={!!busy} onClick={() => act("invoke")}>
                  Send once
                </Button>
                <Button variant="secondary" onClick={clear}>
                  Discard preview
                </Button>
              </div>
            </section>
          )}
          <fieldset className={actions} disabled={!!busy && !invoking}>
            {cancel ? (
              <ToolConfirmation
                message="Cancel this run? It cannot be resumed."
                confirm="Confirm cancel"
                cancel={() => setCancel(false)}
                accept={() => act("cancel")}
              />
            ) : (
              <>
                {active.state === "ready" &&
                  !preview &&
                  !invoking &&
                  !exhausted &&
                  !manage && (
                    <Button onClick={() => act("preview")}>Preview step</Button>
                  )}
                {canPause && !exhausted && (
                  <Button variant="secondary" onClick={() => act("pause")}>
                    Pause run
                  </Button>
                )}
                {active.state === "paused" && !exhausted && (
                  <Button onClick={() => act("resume")}>Resume run</Button>
                )}
                {canCancel && (
                  <Button
                    variant="danger"
                    onClick={() => {
                      clear();
                      setCancel(true);
                    }}
                  >
                    Cancel run
                  </Button>
                )}
                {!invoking && (
                  <Button variant="ghost" onClick={() => refresh(page, 0)}>
                    Back to workflows
                  </Button>
                )}
              </>
            )}
          </fieldset>
        </section>
      )}
      <fieldset
        disabled={!!busy}
        className="min-w-0 space-y-3 border-t border-border-subtle pt-3"
      >
        <div className={actions}>
          <h3 className={sectionTitle}>Run history</h3>
          <Button
            size="sm"
            variant="ghost"
            onClick={() => refresh(page, offset)}
          >
            Refresh history
          </Button>
        </div>
        {!history.length && !busy && !error && (
          <p className={hint}>
            {offset ? "No older runs." : "No previous runs."}
          </p>
        )}
        {history.map((row) => (
          <div key={row.id} className="space-y-1">
            <div className={actions}>
              <strong>
                {row.workflowId} v{row.version}
              </strong>{" "}
              · {row.state} · {new Date(row.createdAt).toLocaleString()}
              {Date.parse(row.expiresAt) > Date.now() &&
                validThread(row.id) &&
                ["ready", "running", "paused", "completed"].includes(
                  row.state,
                ) && (
                  <>
                    <Button
                      size="sm"
                      variant="secondary"
                      onClick={() => open(row)}
                    >
                      Open run
                    </Button>
                    {row.state !== "completed" && (
                      <Button
                        size="sm"
                        variant="ghost"
                        onClick={() => {
                          // Protective controls only need the owner's history and epoch.
                          // No step result access is required after a grant is revoked.
                          clear();
                          setInsufficient(false);
                          clearError();
                          setManage(true);
                          setActive(row);
                        }}
                      >
                        Manage run
                      </Button>
                    )}
                  </>
                )}
            </div>
            <p className={hint}>
              {row.id} · {row.spent}/{row.budget}s used
            </p>
            {!!row.results?.length && (
              <details>
                <summary className="cursor-pointer text-xs text-text-secondary">
                  Step lineage
                </summary>
                <ToolData data={row.results} />
              </details>
            )}
          </div>
        ))}
        <WorkflowPages
          label="Run pages"
          offset={offset}
          count={history.length}
          load={(next) => refresh(page, next)}
        />
      </fieldset>
    </div>
  );
}

interface Preview {
  step: string;
  definition: Step;
  name: string;
  endpoint: string;
  arguments: Values;
  nonce: string;
  digest: string;
  expiresAt: string;
}
function typed(values: Values) {
  return (
    !!values &&
    typeof values === "object" &&
    !Array.isArray(values) &&
    Object.values(values).every(
      (value) => typeof value === "boolean" || Number.isSafeInteger(value),
    )
  );
}
function matches(p: Preview, run: WorkflowRun, reviewed?: Revision) {
  const step = reviewed ? reviewed.steps[run.next] : p.definition;
  if (
    !step ||
    step.id !== p.step ||
    p.definition.id !== step.id ||
    step.toolId !== p.definition.toolId ||
    step.digest !== p.definition.digest ||
    step.timeout !== p.definition.timeout ||
    !validThread(step.toolId) ||
    !/^[a-f0-9]{64}$/.test(step.digest) ||
    !validThread(p.nonce) ||
    !/^[a-f0-9]{64}$/.test(p.digest) ||
    !(Date.parse(p.expiresAt) > Date.now()) ||
    !(Date.parse(run.expiresAt) > Date.now()) ||
    !p.endpoint.startsWith("https://") ||
    !p.name ||
    !typed(p.arguments) ||
    Object.keys(step.inputs).length !== Object.keys(p.arguments).length
  )
    return false;
  return Object.entries(step.inputs).every(([key, mapping]) => {
    const expected =
      "value" in mapping
        ? mapping.value
        : run.results?.find((r) => r.step === mapping.from)?.output?.[
            mapping.field
          ];
    return Object.hasOwn(p.arguments, key) && p.arguments[key] === expected;
  });
}
