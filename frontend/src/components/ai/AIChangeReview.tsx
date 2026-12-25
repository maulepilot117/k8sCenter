import { useCallback, useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type AIOperation,
  type AIPlan,
  type AIPlanItem,
  type AIVerification,
  changeAPI,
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
import { TrackedApplyPanel } from "../changes/TrackedApplyPanel.tsx";
import { UnifiedDiff } from "../UnifiedDiff.tsx";
import { useExpired } from "./ConsentReview.tsx";

interface ReviewProps {
  planID: string;
  initialPlan?: AIPlan;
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
    plan.approvalEligible &&
    !plan.advisory &&
    /^[a-f0-9]{64}$/.test(plan.digest) &&
    plan.items.every((item) => item.dryRun && item.request && item.operationId)
  );
}

export function AIChangeReview(props: ReviewProps): React.JSX.Element {
  const scope = useAIScope();
  const [pin] = useState(scope);
  if (!scope || !pin || scope.key !== pin.key)
    return (
      <p role="status">The session or cluster changed. Start a new preview.</p>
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
  const sent = useRef(false);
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
        if (data !== planID || sent.current) return;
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
      sent.current ||
      busy ||
      retired ||
      (action === "approve" &&
        (problem || message || operationId || expired || invalidated.current))
    )
      return;
    setBusy(true);
    setProblem("");
    const api = changeAPI(clusterId, signal);
    let id = "";
    try {
      if (action !== "approve") {
        sent.current = true;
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
      if (signal.aborted || sent.current || invalidated.current) return;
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
      sent.current = true;
      id = uuidv4();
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
      } else if (error instanceof ApiError && error.reason === "plan_conflict")
        setMessage(stale);
      else if (
        error instanceof ApiError &&
        [400, 401, 403, 404, 428, 429].includes(error.status)
      )
        setProblem(
          "Approval unavailable. Check access or request limits, then reject the preview before editing.",
        );
      else if (id) {
        // An interrupted response can hide a partial write. Read only the
        // operation we sent, even when the server didn't return its ID.
        setOperationId(id);
      } else {
        setProblem(
          "This preview could not be confirmed. Check access and reject the preview before editing.",
        );
      }
    } finally {
      sent.current = false;
      if (!signal.aborted) setBusy(false);
    }
  }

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
              scopeKey={key}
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
              {!eligible(plan) ? (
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
        {onDismiss && (
          <Button
            variant="ghost"
            disabled={busy || (!plan && !blocked)}
            onClick={onDismiss}
          >
            Close
          </Button>
        )}
        {plan && !retired && (!expired || operationId) && (
          <Button
            variant="secondary"
            disabled={busy}
            onClick={() => decide("reject")}
          >
            Reject
          </Button>
        )}
        {expired && !operationId && onStartOver && (
          <Button
            variant="secondary"
            disabled={busy}
            onClick={() => onStartOver()}
          >
            Start new draft
          </Button>
        )}
        {onEdit && plan && (!expired || operationId) && (
          <Button
            variant="secondary"
            disabled={busy}
            onClick={() => (retired ? onEdit(plan) : decide("edit"))}
          >
            {blocked || operationId ? "Re-preview" : "Edit draft"}
          </Button>
        )}
        {plan && !operationId && (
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
  id,
  scopeKey,
  onConsumed,
}: {
  plan: AIPlan;
  id: string;
  scopeKey: string;
  onConsumed: () => void;
}) {
  const [operation, setOperation] = useState<AIOperation>();
  const [snapshot, setSnapshot] = useState<AIVerification>();
  const [unknown, setUnknown] = useState(false);
  useEffect(() => {
    const c = new AbortController();
    const stop = watchScope(scopeKey, c);
    const api = changeAPI(plan.clusterId, c.signal);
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
          op.planId !== plan.id ||
          !matchesOperation(op, plan)
        )
          throw new Error();
        if (!confirmed) {
          confirmed = true;
          onConsumed();
        }
        setOperation(op);
        const live = await api.verify(id);
        if (c.signal.aborted) return;
        if (live.operationId !== id || !matchesItems(live, plan))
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
  }, [id, plan, scopeKey, onConsumed]);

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
      {changed > 0 && changed < plan.items.length && (
        <strong className="text-warning">Partial execution</strong>
      )}
      {unknown && (
        <p className="text-warning">
          Verification unavailable or timed out. Check live resources before
          deciding what to do next.
        </p>
      )}
      {plan.items.map((item) => {
        const result = operation?.items.find(
          (i) => i.operationId === item.operationId,
        );
        const live = snapshot?.items.find(
          (i) => i.operationId === item.operationId,
        );
        const status = unknown ? "unknown" : (live?.status ?? "checking");
        return (
          <article
            key={item.operationId}
            className="space-y-2 rounded-lg border border-border-subtle bg-base p-3"
          >
            <h4 className="m-0 font-semibold">{item.target}</h4>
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
              {result?.status === "failed"
                ? "Write failed"
                : item.target.startsWith("core/v1/services/")
                  ? `Service configuration ${status}`
                  : `Rollout ${status}`}
            </strong>
            {!unknown && live?.generation !== undefined && (
              <p className="m-0 text-xs text-text-secondary">
                Observed generation {live.observedGeneration ?? "?"} /{" "}
                {live.generation} · Available replicas{" "}
                {live.availableReplicas ?? "?"} / {live.desiredReplicas ?? "?"}
              </p>
            )}
            {result?.receiptId === item.operationId && (
              <Receipt id={item.operationId} plan={plan} scopeKey={scopeKey} />
            )}
          </article>
        );
      })}
      <p>No automatic rollback. Review a new preview before reverting.</p>
    </section>
  );
}

function matchesItems(response: AIOperation | AIVerification, plan: AIPlan) {
  return (
    response.items.length === plan.items.length &&
    plan.items.every((item) =>
      response.items.some((row) => row.operationId === item.operationId),
    )
  );
}
function matchesOperation(op: AIOperation, plan: AIPlan) {
  return (
    op.clusterId === plan.clusterId &&
    op.generation === plan.generation &&
    matchesItems(op, plan)
  );
}

function Receipt({
  id,
  plan,
  scopeKey,
}: {
  id: string;
  plan: AIPlan;
  scopeKey: string;
}) {
  const [receipt, setReceipt] = useState<ReceiptDetail>();
  useEffect(() => {
    const c = new AbortController();
    const stop = watchScope(scopeKey, c);
    getReceipt(id, c.signal)
      .then((r) => {
        if (
          !c.signal.aborted &&
          r.operationId === id &&
          r.clusterId === plan.clusterId &&
          r.clusterGeneration === plan.generation &&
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
  }, [id, plan, scopeKey]);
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
