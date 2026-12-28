import { useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type Budget,
  builtinAgentName,
  type PolicySet,
  type ReviewedModel,
} from "@/lib/ai-api.ts";
import type { AgentRevision } from "@/lib/ai-editors.ts";
import { apiPost } from "@/lib/api.ts";
import { uuidv4 } from "@/lib/uuid.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";

interface Scope {
  endpoint: string;
  provider: string;
  model: string;
  agentId: string;
  agentRev: number;
  actorIds: string[];
  groups: string[][];
  namespaces: string[];
  targets: string[];
  fields: string[];
  tools: string[];
  profile: string;
  level: number;
  strict: boolean;
  automaticWorkload: boolean;
  expiresAt: string;
  budgetRequired: boolean;
  budgets: (Budget & {
    actorId?: string;
    agentId?: string;
    model?: string;
    routeId?: string;
    bindingId?: string;
  })[];
  denies: number;
  blocked: boolean;
}
interface Preview extends ReviewedModel {
  reverse: boolean;
  changes: string[];
  available: string[];
  expiresAt: string;
  digest: string;
  routeRev: number;
  bindingId: string;
  generation: string;
  before: Scope;
  after: Scope;
}
const changes: Record<string, string> = {
  "optional-budget":
    "Allow investigations without an active spending window. Existing caps still apply.",
  "automatic-workload":
    "Make this the workload default and send allowed summaries without asking each time.",
  "parent-targets":
    "Use all targets allowed by the parent grant, including any additional resource UIDs shown below.",
  restore: "Restore the previous restrictions for this model.",
};
function describe(id: string, reverse: boolean) {
  return reverse && id !== "restore"
    ? `Undo this change — ${changes[id]}`
    : changes[id];
}
function rows(s: Scope): Record<string, string> {
  const now = Date.now();
  const active =
    s.budgets?.filter(
      (b) => Date.parse(b.startsAt) <= now && now < Date.parse(b.endsAt),
    ) ?? [];
  const individual = [
    ...new Set(s.budgets?.flatMap((b) => (b.actorId ? [b.actorId] : []))),
  ];
  const sharedWindow = active.some((b) => !b.actorId);
  const list = (values: string[], fallback = "None") =>
    values?.join(", ") || fallback;
  return {
    Access: s.blocked
      ? "Blocked by existing restrictions"
      : s.budgetRequired && !active.length
        ? "Blocked until a spending window is active"
        : !sharedWindow && individual.length
          ? "Check each user's active windows below. One user's window cannot cover another user."
          : "Subject to Kubernetes permissions and remaining checks",
    Destination: [s.provider, s.endpoint || "Unavailable", s.model].join(" · "),
    Agent: `${s.agentId} (revision ${s.agentRev})`,
    Users: list(s.actorIds, "No additional user restriction"),
    "Required groups":
      s.groups?.map((g) => `(${g.join(" or ")})`).join(" and ") || "None",
    Namespaces: list(s.namespaces),
    "Resource UIDs": list(s.targets),
    "Data sent": `${s.profile} · ${list(s.fields)}`,
    Tools: `${list(s.tools)} · Level ${s.level}`,
    Approval: s.automaticWorkload
      ? "Automatic for allowed read-only workload summaries"
      : s.strict
        ? "Before every transfer"
        : "Once per investigation",
    "Deny rules": s.denies
      ? `${s.denies} retained. These can further restrict the access shown here.`
      : "None",
    "Access ends": s.expiresAt,
    "Spending window": s.budgetRequired
      ? "Required"
      : individual.length
        ? `Required for ${individual.join(", ")}. Optional for other users' reviewed investigations only.`
        : "Optional for reviewed investigations only",
    Limits:
      s.budgets
        ?.map((b) =>
          [
            b.id,
            b.actorId && `User ${b.actorId}`,
            b.agentId && `Agent ${b.agentId}`,
            b.model,
            b.routeId && `Connection ${b.routeId}`,
            b.bindingId && `Cluster binding ${b.bindingId}`,
            `${b.startsAt} to ${b.endsAt}`,
            `${b.calls} calls`,
            `${b.tokens} tokens`,
            `${b.bytes} bytes`,
            b.costMicros && `${b.costMicros} millionths of ${b.currency}`,
          ]
            .filter(Boolean)
            .join(" · "),
        )
        .join("\n") || "No matching windows",
  };
}
function Comparison({ preview }: { preview: Preview }) {
  const before = rows(preview.before),
    after = rows(preview.after);
  return (
    <dl className="divide-y divide-border-subtle rounded-lg border border-border-subtle">
      {Object.keys(before).map((label) => (
        <div key={label} className="grid gap-1 p-3 sm:grid-cols-[9rem_1fr_1fr]">
          <dt className="font-medium">{label}</dt>
          {before[label] === after[label] ? (
            <dd className="whitespace-pre-line sm:col-span-2">
              <span className="text-text-secondary">Unchanged · </span>
              {before[label]}
            </dd>
          ) : (
            <>
              <dd className="whitespace-pre-line">Current · {before[label]}</dd>
              <dd className="whitespace-pre-line font-medium">
                Proposed · {after[label]}
              </dd>
            </>
          )}
        </div>
      ))}
    </dl>
  );
}

export function AccessReview({
  agents = [],
  policies,
  reviewed,
  reload,
  discard,
}: {
  policies: PolicySet;
  agents?: AgentRevision[];
  reviewed: ReviewedModel[];
  reload: () => void;
  discard: () => boolean;
}) {
  const options =
    policies.grants?.flatMap((g) =>
      (g.assignments?.length
        ? g.assignments
        : [{ id: undefined, model: g.model, agentId: g.agentId }]
      ).map((a) => ({
        grantId: g.id,
        assignmentId: a.id,
        label: [
          a.model,
          agents.find((agent) => agent.id === a.agentId)?.config.name ??
            builtinAgentName(a.agentId ?? "") ??
            a.agentId,
          g.routeId.slice(0, 8),
          a.id?.slice(0, 8) ?? g.id.slice(0, 8),
        ].join(" · "),
        reverse: reviewed.some(
          (m) =>
            m.grantId === g.id &&
            m.assignmentId === a.id &&
            m.policyRev === policies.revision,
        ),
      })),
    ) ?? [];
  const [index, setIndex] = useState(0);
  const [preview, setPreview] = useState<Preview>();
  const [confirmed, setConfirmed] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);
  useEffect(() => {
    if (!preview) return;
    const timer = setTimeout(
      () => {
        setPreview(undefined);
        setError(
          "This comparison expired. Reload to review the current settings.",
        );
      },
      Math.max(0, Date.parse(preview.expiresAt) - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [preview]);
  const option = options[index];
  if (!option) return null;
  const { grantId, assignmentId, reverse } = option;
  async function submit(selected: string[], apply?: Preview) {
    if (request.current || !discard()) return;
    const controller = new AbortController();
    request.current = controller;
    const opts = { clusterId: policies.clusterId, signal: controller.signal };
    const req = { grantId, assignmentId, reverse, changes: selected };
    setBusy(true);
    setPreview(undefined);
    setConfirmed([]);
    const path = "/v1/ai/admin/model-access/";
    try {
      if (apply) {
        if (
          Date.parse(apply.expiresAt) <= Date.now() ||
          !selected.every((id) => confirmed.includes(id))
        )
          throw new Error();
        const { digest, expiresAt, policyRev, routeRev } = apply;
        await apiPost(
          `${path}apply`,
          {
            ...req,
            digest,
            expiresAt,
            policyRev,
            routeRev,
            operationId: uuidv4(),
            confirmed: selected,
          },
          opts,
        );
        if (!opts.signal.aborted) reload();
      } else {
        const { data } = await apiPost<Preview>(`${path}preview`, req, opts);
        if (opts.signal.aborted) return;
        if (
          data.grantId !== grantId ||
          data.assignmentId !== assignmentId ||
          data.reverse !== reverse ||
          data.policyRev !== policies.revision ||
          data.routeRev !==
            policies.grants.find((g) => g.id === grantId)?.routeRev ||
          data.bindingId !== policies.bindingId ||
          data.generation !== policies.generation ||
          !(Date.parse(data.expiresAt) > Date.now()) ||
          !data.digest ||
          !(data.changes ?? []).every((id) => Object.hasOwn(changes, id))
        )
          throw new Error();
        setPreview({ ...data, changes: data.changes ?? [] });
      }
    } catch {
      if (!opts.signal.aborted)
        setError(
          apply
            ? "Could not confirm the result. Reload to check current access before trying again."
            : "Could not compare this model. Reload and check the saved connection, agent and grant.",
        );
    } finally {
      request.current = null;
      if (!opts.signal.aborted) setBusy(false);
    }
  }
  return (
    <section
      aria-label="Existing model access"
      className="space-y-3 border-b border-border-subtle p-4 sm:p-5"
    >
      <h2 className="font-semibold">
        Existing model access · {policies.clusterId}
      </h2>
      {reviewed.length > 0 && (
        <p>
          Saving cluster grants replaces the policy and clears simpler setup
          choices. The editor shows the original rules.
        </p>
      )}
      <div className="flex flex-wrap items-center gap-3">
        <select
          aria-label="Connected model to review"
          className={`${FORM_CONTROL_CLASS} max-w-full sm:w-auto`}
          value={index}
          disabled={busy || !!error}
          onChange={(e) => {
            setIndex(Number(e.target.value));
            setPreview(undefined);
            setConfirmed([]);
          }}
        >
          {options.map((o, i) => (
            <option key={o.grantId + (o.assignmentId ?? "")} value={i}>
              {o.label}
              {o.reverse ? " · Reviewed" : ""}
            </option>
          ))}
        </select>
        {!preview && !error && (
          <Button
            variant="secondary"
            disabled={busy}
            onClick={() => submit([])}
          >
            {reverse ? "Review previous setup" : "Review simpler setup"}
          </Button>
        )}
      </div>
      {busy && <p role="status">Checking access…</p>}
      {error && (
        <div role="alert">
          {error}{" "}
          <Button
            variant="secondary"
            onClick={() => {
              if (discard()) reload();
            }}
          >
            Reload settings
          </Button>
        </div>
      )}
      {preview && (
        <>
          <p>
            Compare access before saving. Your saved connection, previous
            spending and approvals for Kubernetes changes stay in place. No
            model request is sent.
          </p>
          {!reverse &&
            preview.available?.map((id) => (
              <label key={id} className="flex items-start gap-2">
                <input
                  className="mt-1"
                  type="checkbox"
                  checked={preview.changes.includes(id)}
                  onChange={(e) =>
                    submit(
                      e.target.checked
                        ? [...preview.changes, id]
                        : preview.changes.filter((x) => x !== id),
                    )
                  }
                />
                {changes[id]}
              </label>
            ))}
          <Comparison preview={preview} />
          {preview.changes.map((id) => (
            <label key={id} className="flex items-start gap-2 font-medium">
              <input
                className="mt-1"
                type="checkbox"
                checked={confirmed.includes(id)}
                onChange={(e) =>
                  setConfirmed(
                    e.target.checked
                      ? [...confirmed, id]
                      : confirmed.filter((x) => x !== id),
                  )
                }
              />
              Confirm — {describe(id, reverse)}
            </label>
          ))}
          <div className="flex flex-wrap items-center gap-3">
            <Button
              disabled={!preview.changes.every((id) => confirmed.includes(id))}
              onClick={() => submit(preview.changes, preview)}
            >
              {reverse ? "Restore previous setup" : "Apply simpler setup"}
            </Button>
            <Button variant="secondary" onClick={() => setPreview(undefined)}>
              Cancel review
            </Button>
            <span className="text-xs text-text-secondary">
              Comparison expires{" "}
              {new Date(preview.expiresAt).toLocaleTimeString()}
            </span>
          </div>
        </>
      )}
    </section>
  );
}
