import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type AIOperation,
  type AIPlan,
  type AIPlanItem,
  type AIVerification,
  changeAPI,
  validThread,
} from "@/lib/ai-api.ts";
import { ApiError } from "@/lib/api.ts";
import { getReceipt } from "@/lib/change-api.ts";
import { receiptHref } from "@/lib/change-copy.ts";
import type { ReceiptDetail } from "@/lib/change-types.ts";
import { resourceHref } from "@/lib/k8s-links.ts";
import { uuidv4 } from "@/lib/uuid.ts";
import {
  type PinnedScope,
  useAIScope,
  watchScope,
} from "@/src/lib/ai-session.ts";
import { firstBy } from "@/src/lib/first-by.ts";
import { TrackedApplyPanel } from "../changes/TrackedApplyPanel.tsx";
import { UnifiedDiff } from "../UnifiedDiff.tsx";
import { useExpired } from "./ConsentReview.tsx";

interface ReviewProps {
  planID: string;
  initialPlan?: AIPlan;
  recoverOperation?: string;
  onSubmitting?: (id?: string) => void;
  onComplete: (id: string) => void;
  onEdit?: (plan?: AIPlan) => void;
  onStartOver?: () => void;
  onDismiss?: () => void;
}

function matches(plan: AIPlan, id: string, scope: PinnedScope) {
  return (
    plan.id === id &&
    plan.clusterId === scope.clusterId &&
    plan.generation === scope.generation &&
    plan.items.length > 0
  );
}
function eligible(plan: AIPlan) {
  return (
    plan.approvalEligible === true &&
    !plan.advisory &&
    /^[a-f0-9]{64}$/.test(plan.digest) &&
    plan.items.every(
      (item) =>
        item.dryRun &&
        item.request &&
        item.operationId &&
        (item.verb === "scale"
          ? plan.items.length === 1 &&
            item.uid &&
            item.resourceVersion &&
            item.scale &&
            Number.isInteger(item.scale.current) &&
            item.scale.current >= 0 &&
            Number.isInteger(item.scale.desired) &&
            item.scale.desired >= 0 &&
            item.scale.desired <= 2147483647 &&
            item.request.replicas === item.scale.desired &&
            item.dryRun.replicas === item.scale.desired
          : !item.scale),
    )
  );
}

export function AIChangeReview(props: ReviewProps): React.JSX.Element {
  const scope = useAIScope();
  const [pin] = useState(scope);
  if (!scope || !pin || scope.key !== pin.key)
    return (
      <p role="status">The session or cluster changed. Start a new preview.</p>
    );
  // A consumed plan cannot be reopened. The operation locator only allows
  // authenticated result reads, never another approval or an editable draft.
  if (props.recoverOperation)
    return (
      <section className="space-y-4 wrap-anywhere p-4 text-sm">
        <h3 className="m-0 font-semibold">Change results</h3>
        <p>
          Cluster {pin.clusterId} · registration {pin.generation}
        </p>
        <Results
          key={`${props.recoverOperation}.${props.planID}`}
          id={props.recoverOperation}
          planID={props.planID}
          scope={pin}
        />
        <Button variant="secondary" onClick={props.onDismiss}>
          Close
        </Button>
      </section>
    );
  return <Review key={props.planID} {...props} scope={pin} />;
}

const stale = "This preview is stale. Re-preview before approving.";

function Review({
  planID,
  initialPlan: seed,
  onEdit,
  onStartOver,
  onDismiss,
  onComplete,
  onSubmitting,
  scope,
}: ReviewProps & { scope: PinnedScope }) {
  const { clusterId, key } = scope;
  const [initialPlan] = useState(seed);
  const [plan, setPlan] = useState<AIPlan | undefined>(() =>
    initialPlan && matches(initialPlan, planID, scope)
      ? initialPlan
      : undefined,
  );
  const [message, setMessage] = useState("");
  const [problem, setProblem] = useState("");
  const [busy, setBusy] = useState(false);
  const [operationId, setOperationId] = useState("");
  const [retired, setRetired] = useState(false);
  const expired = useExpired(plan?.expiresAt);
  const controller = useRef<AbortController | null>(null);
  const channel = useRef<BroadcastChannel | undefined>(undefined);
  const decision = useRef<"checking" | "submitting" | null>(null);
  const invalidated = useRef(false);
  const retire = useCallback(() => {
    setRetired(true);
    channel.current?.postMessage(planID);
  }, [planID]);

  useEffect(() => {
    const c = new AbortController();
    controller.current = c;
    const stop = watchScope(key, c);
    let broadcast: BroadcastChannel | undefined;
    try {
      broadcast = new window.BroadcastChannel("kc-ai-plan");
      channel.current = broadcast;
      broadcast.onmessage = ({ data }) => {
        if (data !== planID || decision.current === "submitting") return;
        // A tab message can veto an approval, but cannot prove retirement.
        // Leave the scope controller available for explicit rejection.
        invalidated.current = true;
        setMessage(stale);
      };
    } catch {
      // Server revalidation is required even when cross-tab messages work.
    }
    if (!initialPlan) {
      changeAPI(clusterId, c.signal)
        .read(planID)
        .then((fresh) => {
          if (c.signal.aborted) return;
          if (matches(fresh, planID, scope)) setPlan(fresh);
          else setMessage(stale);
        })
        .catch(() => {
          if (!c.signal.aborted)
            setMessage("This preview is unavailable or expired.");
        });
    } else if (!matches(initialPlan, planID, scope)) setMessage(stale);
    return () => {
      stop();
      broadcast?.close();
      channel.current = undefined;
    };
  }, [key, clusterId, initialPlan, planID, scope]);

  async function decide(action: "approve" | "reject" | "edit") {
    const signal = controller.current?.signal;
    if (
      !plan ||
      !signal ||
      signal.aborted ||
      decision.current !== null ||
      busy ||
      retired ||
      (action === "approve" &&
        (problem || message || operationId || expired || invalidated.current))
    )
      return;
    // React may batch two clicks before busy disables the button. Claim the
    // decision before the first await, but still accept cross-tab vetoes
    // until the approval write starts.
    decision.current = action === "approve" ? "checking" : "submitting";
    setBusy(true);
    setProblem("");
    let id = "";
    try {
      const api = changeAPI(clusterId, signal);
      if (action !== "approve") {
        const result = await api.reject(planID, plan.digest);
        if (signal.aborted) return;
        if (
          !result ||
          typeof result !== "object" ||
          !("id" in result) ||
          result.id !== planID ||
          !("status" in result) ||
          result.status !== "rejected"
        )
          throw new Error();
        retire();
        setMessage("Preview rejected.");
        if (action === "edit") onEdit?.(plan);
        else onDismiss?.();
        return;
      }
      // Re-read the single-use server record. Never silently replace the
      // displayed preview with a different revision during approval.
      const fresh = await api.read(planID);
      if (signal.aborted || invalidated.current) return;
      if (
        !matches(fresh, planID, scope) ||
        fresh.digest !== plan.digest ||
        fresh.revision !== plan.revision ||
        fresh.expiresAt !== plan.expiresAt ||
        !(Date.parse(plan.expiresAt) > Date.now()) ||
        !eligible(plan) ||
        !eligible(fresh)
      ) {
        setMessage(stale);
        return;
      }
      decision.current = "submitting";
      const next = uuidv4();
      // Write the opaque locator first, even if the approval response is lost.
      onSubmitting?.(next);
      id = next;
      const response = await api.approve(planID, plan.digest, id);
      if (signal.aborted) return;
      setOperationId(id);
      if (response.operationId === id) onComplete(id);
    } catch (error) {
      if (signal.aborted) return;
      if (action !== "approve") {
        // A rejection conflict can also mean a digest or session mismatch.
        setProblem(
          "Rejection was not confirmed. Check the original preview and any pending operation before editing.",
        );
      } else if (scale && id) {
        // A conflict or denial can occur after consumption. Preserve the
        // locator even when the server can't confirm the write.
        setOperationId(id);
      } else if (
        error instanceof ApiError &&
        error.reason === "plan_conflict"
      ) {
        if (id) onSubmitting?.();
        setMessage(stale);
      } else if (
        error instanceof ApiError &&
        [400, 401, 403, 404, 428, 429].includes(error.status)
      ) {
        if (id) onSubmitting?.();
        setProblem(
          "Approval unavailable. Check access or request limits, then reject the preview before editing.",
        );
      } else if (id) {
        // An interrupted response can hide a partial write. Read only the
        // operation we sent, even when the server didn't return its ID.
        setOperationId(id);
      } else {
        setProblem(
          "This preview could not be confirmed. Check access and reject the preview before editing.",
        );
      }
    } finally {
      decision.current = null;
      if (!signal.aborted) setBusy(false);
    }
  }

  const scale = plan?.items.some((item) => item.verb === "scale" || item.scale);
  const blocked =
    message ||
    (expired &&
      "The preview time has elapsed. Start a new draft to request another preview.");
  return (
    <section
      aria-label="Review change"
      className="min-w-0 space-y-4 wrap-anywhere rounded-xl border border-border-primary bg-elevated p-4 text-sm text-text-primary"
    >
      <h3 className="m-0 font-semibold">
        {operationId ? "Change results" : "Review change"}
      </h3>
      {plan && (
        <>
          <dl className="m-0 grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-1.5 text-xs [&_dd]:m-0 [&_dt]:text-text-secondary">
            <dt>Cluster</dt>
            <dd>
              {plan.clusterId} · registration {plan.generation}
            </dd>
            <dt>Agent</dt>
            <dd>
              {plan.agentId} v{plan.agentRev} · policy v{plan.policyRev}
            </dd>
            <dt>Preview</dt>
            <dd>
              Revision {plan.revision} · {plan.items.length}{" "}
              {plan.items.length === 1 ? "object" : "objects"}
            </dd>
            <dt>Expires</dt>
            <dd>
              <time dateTime={plan.expiresAt}>
                {new Date(plan.expiresAt).toLocaleString()}
              </time>
            </dd>
          </dl>
          {operationId ? (
            <Results
              plan={plan}
              id={operationId}
              scope={scope}
              planID={planID}
              onConsumed={retire}
            />
          ) : (
            <>
              <div className="grid gap-4 md:grid-cols-2">
                <div>
                  <h4 className="m-0 font-medium">
                    Observations and missing sources
                  </h4>
                  {plan.observations?.map((note) => (
                    <p key={note} className="my-1 text-text-secondary">
                      {note}
                    </p>
                  ))}
                </div>
                <div>
                  <h4 className="m-0 font-medium">Predicted impact</h4>
                  {plan.predictions?.map((note) => (
                    <p key={note} className="my-1 text-text-secondary">
                      {note}
                    </p>
                  ))}
                </div>
              </div>
              {plan.items.map((item) => (
                <ObjectPreview key={item.operationId} item={item} />
              ))}
              {scale && !eligible(plan) ? (
                <p role="status" className="text-text-secondary">
                  Preview only. No replicas have been changed. This preview
                  cannot be approved.
                </p>
              ) : !eligible(plan) ? (
                <p role="status" className="text-warning">
                  Advisory only. This preview cannot be approved.
                </p>
              ) : (
                <p className="text-text-secondary">
                  Approval sends these exact requests once. Admission can still
                  change the result. A difference stops further writes.
                </p>
              )}
            </>
          )}
        </>
      )}
      {!operationId &&
        (blocked ? (
          <p role="status" className="text-warning">
            {blocked}
          </p>
        ) : (
          !plan && <p role="status">Loading preview…</p>
        ))}
      {problem && !retired && (
        <p role="alert" className="text-warning">
          {problem}
        </p>
      )}
      <div className="flex flex-wrap justify-end gap-2">
        {onDismiss &&
          (!scale || expired || retired || problem || operationId) && (
            <Button
              variant="ghost"
              disabled={busy || (!plan && !blocked)}
              onClick={onDismiss}
            >
              Close
            </Button>
          )}
        {plan &&
          !retired &&
          !(scale && operationId) &&
          (!expired || operationId) && (
            <Button
              variant="secondary"
              disabled={busy}
              onClick={() => decide("reject")}
            >
              {scale ? "Cancel" : "Reject"}
            </Button>
          )}
        {expired && !operationId && (!scale || initialPlan) && onStartOver && (
          <Button
            variant="secondary"
            disabled={busy}
            onClick={() => onStartOver()}
          >
            Start new draft
          </Button>
        )}
        {onEdit &&
          plan &&
          (!scale || (initialPlan && !operationId)) &&
          (!expired || operationId) && (
            <Button
              variant="secondary"
              disabled={busy}
              onClick={() => (retired ? onEdit(plan) : decide("edit"))}
            >
              {blocked || operationId ? "Re-preview" : "Edit draft"}
            </Button>
          )}
        {plan && !operationId && (!scale || eligible(plan)) && (
          <Button
            disabled={!!blocked || busy || !!problem || !eligible(plan)}
            onClick={() => decide("approve")}
          >
            Approve change
          </Button>
        )}
      </div>
    </section>
  );
}

function ObjectPreview({ item }: { item: AIPlanItem }) {
  const [, , kind, namespace, name] = item.target.split("/");
  if (item.verb === "scale" && item.scale)
    return (
      <article className="space-y-2 rounded-lg border border-border-primary bg-surface p-3">
        <h4 className="m-0 font-medium">
          Deployment · {namespace}/{name}
        </h4>
        <p className="m-0 text-lg font-semibold tabular-nums">
          Replicas {item.scale.current} → {item.scale.desired}
        </p>
        <p className="text-xs text-text-secondary">
          {item.dryRun
            ? "Kubernetes dry run passed"
            : item.ownership === "autoscaled"
              ? "Autoscaler detected · no dry run"
              : "Ownership uncertain · no dry run"}{" "}
          · Version {item.resourceVersion}
        </p>
        <h5 className="m-0 font-medium">Expected impact</h5>
        {item.risks?.map((risk) => (
          <p key={risk} className="m-0 text-text-secondary">
            {risk}
          </p>
        ))}
      </article>
    );
  const href = resourceHref(kind, namespace, name);
  return (
    <article className="min-w-0 space-y-3 rounded-lg border border-border-subtle bg-surface p-3">
      <h4 className="m-0 font-semibold">
        <span className="capitalize">{item.verb}</span>{" "}
        {href ? (
          <a href={href} className="text-accent">
            {item.target}
          </a>
        ) : (
          item.target
        )}
      </h4>
      <p className="m-0 text-xs text-text-secondary">
        Namespace {namespace} · Ownership {item.ownership} ·{" "}
        {item.expectedAbsence
          ? "Must be absent"
          : `UID ${item.uid} · version ${item.resourceVersion}`}
      </p>
      {item.risks?.map((risk) => (
        <p key={risk} className="m-0 text-warning">
          {risk}
        </p>
      ))}
      <div className="grid min-w-0 gap-3 lg:grid-cols-2">
        {(
          [
            ["Submitted request", item.request],
            ["Admitted dry run", item.dryRun],
          ] as const
        ).map(([title, payload]) => (
          <div className="min-w-0" key={title}>
            <h5 className="mt-0 mb-1 text-xs font-medium">{title}</h5>
            {payload ? (
              <pre className="m-0 max-h-80 overflow-auto rounded-md bg-base p-3 text-xs">
                {JSON.stringify(payload, null, 2)}
              </pre>
            ) : (
              <p className="text-warning">Unavailable</p>
            )}
          </div>
        ))}
      </div>
      <details>
        <summary className="cursor-pointer text-accent">
          Changes from live state · JSON merge patch
        </summary>
        <UnifiedDiff
          diff={JSON.stringify(item.diff, null, 2)}
          truncated={false}
        />
      </details>
    </article>
  );
}

function Results({
  plan,
  planID,
  id,
  scope,
  onConsumed,
}: {
  plan?: AIPlan;
  planID: string;
  id: string;
  scope: PinnedScope;
  onConsumed?: () => void;
}) {
  const [operation, setOperation] = useState<AIOperation>();
  const [snapshot, setSnapshot] = useState<AIVerification>();
  const [unknown, setUnknown] = useState(false);
  useEffect(() => {
    if (unknown) return;
    const c = new AbortController();
    const stop = watchScope(scope.key, c);
    const api = changeAPI(scope.clusterId, c.signal);
    let expected: AIPlan | AIOperation | undefined = plan;
    let next: ReturnType<typeof setTimeout>;
    let confirmed = false;
    const deadline = setTimeout(() => {
      if (c.signal.aborted) return;
      setUnknown(true);
      c.abort();
      clearTimeout(next);
    }, 120_000);
    async function check() {
      if (c.signal.aborted) return;
      try {
        const op = await api.operation(id);
        if (c.signal.aborted) return;
        if (
          op.operationId !== id ||
          op.planId !== planID ||
          !matchesOperation(op, scope, expected)
        )
          throw new Error();
        if (!confirmed) {
          confirmed = true;
          expected ??= op;
          onConsumed?.();
        }
        setOperation(op);
        const live = await api.verify(id);
        if (c.signal.aborted) return;
        if (live.operationId !== id || !matchesItems(live, op))
          throw new Error();
        setSnapshot(live);
        if (
          op.items.some((i) => ["pending", "running"].includes(i.status)) ||
          live.items.some((i) => i.status === "progressing")
        ) {
          next = setTimeout(check, 4000);
          return;
        }
      } catch {
        if (!c.signal.aborted) setUnknown(true);
      }
      clearTimeout(deadline);
    }
    void check();
    return () => {
      stop();
      clearTimeout(deadline);
      clearTimeout(next);
    };
  }, [id, plan, planID, scope, onConsumed, unknown]);

  const results = useMemo(
    () => firstBy(operation?.items ?? [], (item) => item.operationId),
    [operation],
  );
  const observed = useMemo(
    () => firstBy(snapshot?.items ?? [], (item) => item.operationId),
    [snapshot],
  );
  const items = plan?.items ?? operation?.items ?? [];
  const changed =
    operation?.items.filter((item) =>
      ["succeeded", "diverged"].includes(item.status),
    ).length ?? 0;
  return (
    <section
      aria-label="Operation results"
      aria-live="polite"
      className="space-y-3"
    >
      <p className="text-xs text-text-secondary">Operation {id}</p>
      {changed > 0 && changed < items.length && (
        <strong className="text-warning">Partial execution</strong>
      )}
      {unknown && !operation ? (
        <div className="space-y-2">
          <p className="text-warning">
            Execution unknown. The operation record is unavailable. Check the
            live resource before making another change.
          </p>
          <Button variant="secondary" onClick={() => setUnknown(false)}>
            Check operation again
          </Button>
        </div>
      ) : (
        unknown && (
          <p className="text-warning">
            Verification unavailable or timed out. Check live resources before
            deciding what to do next.
          </p>
        )
      )}
      {items.map((item, index) => {
        const target = plan?.items[index].target;
        const result = results.get(item.operationId);
        const live = observed.get(item.operationId);
        const lastObserved =
          unknown &&
          live &&
          ["healthy", "drifted", "failed", "skipped"].includes(live.status);
        const status =
          unknown && !lastObserved ? "unknown" : (live?.status ?? "checking");
        return (
          <article
            key={item.operationId}
            className="space-y-2 rounded-lg border border-border-subtle bg-base p-3"
          >
            <h4 className="m-0 font-semibold">
              {target ?? `Object ${index + 1}`}
            </h4>
            <p className="m-0">
              Execution · {result?.status ?? (unknown ? "unknown" : "checking")}
            </p>
            <strong
              className={
                status === "failed"
                  ? "text-danger"
                  : status === "healthy"
                    ? "text-success"
                    : "text-text-secondary"
              }
            >
              {lastObserved && "Last observed · "}
              {result?.status === "failed"
                ? "Write failed"
                : target?.startsWith("core/v1/services/")
                  ? `Service configuration ${status}`
                  : target || live?.generation !== undefined
                    ? `Rollout ${status}`
                    : `Verification ${status}`}
            </strong>
            {!unknown && live?.generation !== undefined && (
              <p className="m-0 text-xs text-text-secondary">
                Observed generation {live.observedGeneration ?? "?"} /{" "}
                {live.generation} · Available replicas{" "}
                {live.availableReplicas ?? "?"} / {live.desiredReplicas ?? "?"}
              </p>
            )}
            {result?.receiptId === item.operationId && (
              <Receipt id={item.operationId} scope={scope} />
            )}
          </article>
        );
      })}
      <p>No automatic rollback. Review a new preview before reverting.</p>
    </section>
  );
}

function matchesItems(
  response: AIOperation | AIVerification,
  plan: AIPlan | AIOperation,
) {
  return (
    response.items.length === plan.items.length &&
    plan.items.every((item) =>
      response.items.some((row) => row.operationId === item.operationId),
    )
  );
}
function matchesOperation(
  op: AIOperation,
  scope: PinnedScope,
  expected?: AIPlan | AIOperation,
) {
  return (
    op.clusterId === scope.clusterId &&
    op.generation === scope.generation &&
    op.items.length > 0 &&
    op.items.length <= 2 &&
    op.items.every((i) => validThread(i.operationId)) &&
    new Set(op.items.map((i) => i.operationId)).size === op.items.length &&
    (!expected || matchesItems(op, expected))
  );
}

function Receipt({ id, scope }: { id: string; scope: PinnedScope }) {
  const [receipt, setReceipt] = useState<ReceiptDetail>();
  useEffect(() => {
    const c = new AbortController();
    const stop = watchScope(scope.key, c);
    getReceipt(id, c.signal)
      .then((r) => {
        if (
          !c.signal.aborted &&
          r.operationId === id &&
          r.clusterId === scope.clusterId &&
          r.clusterGeneration === scope.generation &&
          !r.targetGenerationChanged &&
          r.documentCount === 1 &&
          r.summary.notRecorded === 0 &&
          r.verification
        )
          setReceipt(r);
      })
      .catch(() => {
        /* Keep the receipt link when details are unavailable. */
      });
    return stop;
  }, [id, scope]);
  if (!receipt)
    return (
      <a className="block text-accent" href={receiptHref(id)}>
        View change receipt
      </a>
    );
  // Each item gets a fresh single-document receipt. Only a fully recorded
  // receipt proves there are no unattempted or unrecorded documents.
  return (
    <TrackedApplyPanel
      sentOperationId={id}
      tracking={{
        ...receipt,
        notAttempted: 0,
        unrecorded: 0,
        replayed: false,
        warnings: [],
      }}
    />
  );
}
