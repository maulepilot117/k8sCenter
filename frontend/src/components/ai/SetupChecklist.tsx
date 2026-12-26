import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import type { AISettings, OperationsSnapshot } from "@/lib/ai-api.ts";
import { connectionLabel, providerNames } from "@/lib/ai-editors.ts";
import { ApiError, apiGet, apiPost } from "@/lib/api.ts";
import { FORM_CONTROL_CLASS as input } from "@/lib/wizard-constants.ts";
import { isLocalProvider } from "./LocalProviderSetup.tsx";
import type { Choice, Setup } from "./setup.ts";

type Assessment = {
  capacity: {
    calls: string;
    tokens: string;
    bytes: string;
    requiresPrice: boolean;
  };
  providerBound: boolean;
  minimumBytes: number;
  inCatalog: boolean;
  byteCeiling: number;
  model: AISettings["capabilities"][number] | null;
  agentId: string;
  agentRev: number;
  level: number;
  expiresAt: string;
  fields: string[];
  tools: string[];
  targets: string[];
  logTargets: string[];
};
type Link = { href: string; label: string; name: string };
interface Check {
  message: string;
  sizePending?: boolean;
  links?: Link[];
  until?: number;
}
function outcome(a: Setup, r: Assessment, o: OperationsSnapshot): Check {
  const { route, policy, assignment, model } = a;
  if (
    !route ||
    !policy ||
    !assignment ||
    r.agentId !== assignment.agentId ||
    r.agentRev !== assignment.agentRev ||
    o.clusterId !== policy.clusterId ||
    o.generation !== policy.generation ||
    !o.admin ||
    !(Date.parse(r.expiresAt) > Date.now())
  )
    return {
      message: "Access changed. Refresh settings to review the current grant.",
    };
  if (o.paused !== false)
    return { message: "AI is paused or unavailable. Check Operations." };
  if (!r.inCatalog)
    return {
      message:
        "This assignment is outside the model picker’s lookup limit. Choose a listed assignment or narrow the grant targets.",
    };
  const until = Math.min(
    Date.parse(r.expiresAt),
    Date.parse(o.pressure?.lastInteractiveWorkerAt ?? "") + 60000,
  );
  if (!(until > Date.now()))
    return {
      message:
        "No recent interactive or shared worker check-in. Check Operations and retry.",
    };
  const m = r.model;
  if (
    !m ||
    m.routeId !== route.id ||
    m.routeRev !== route.revision ||
    m.model !== model ||
    !m.streaming ||
    !Number.isSafeInteger(m.contextLimit) ||
    !m.contextLimit ||
    m.contextLimit < 2
  )
    return {
      message:
        "Verify streaming and the context limit for this model in Routing.",
    };
  if (!r.providerBound)
    return {
      message: isLocalProvider(route.kind)
        ? "Open Routing → Operator instructions and check bindings.json for this exact connection revision, model, endpoint and credential digest. Restart the backend after changing approvals."
        : "Check the provider’s installation approval, endpoint and credentials before using this model.",
    };
  const c = r.capacity;
  if (
    !Number.isSafeInteger(r.minimumBytes) ||
    r.minimumBytes < 1 ||
    r.minimumBytes > r.byteCeiling
  )
    return {
      message:
        "Cannot fit the minimum request. Check the agent’s byte limit and model configuration.",
    };
  if (c.requiresPrice)
    return {
      message:
        "A cost limit requires verified pricing. This request cannot guarantee a price.",
    };
  const balance = `${c.calls} calls, ${c.tokens} tokens and ${c.bytes} bytes available across applicable limits.`;
  if (
    BigInt(c.calls) < 1n ||
    BigInt(c.tokens) < BigInt(m.contextLimit) ||
    BigInt(c.bytes) < BigInt(r.minimumBytes)
  )
    return {
      message: `The remaining budget cannot cover the first reservation. Allow at least ${r.minimumBytes.toLocaleString()} bytes before adding evidence. ${balance}`,
    };
  if (
    !(r.level >= 1) ||
    !["prompt", "output", "instructions"].every((f) => r.fields?.includes(f))
  )
    return {
      message:
        "Edit access to allow questions, agent instructions and responses at level 1 or higher.",
    };
  const links: Link[] = [];
  const supports = (id: string, f: string) =>
    r.tools?.includes(id) && r.fields.includes(f);
  const logs = supports("logs", "logs");
  const sre =
    (r.agentId === "sre" || assignment.defaultFor?.includes("workload")) &&
    supports("dependency-graph", "graph");
  const review = r.level >= 2 && supports("deployment-status", "status");
  for (const pin of r.targets) {
    const [group, version, resource, ns, name, uid] = pin.split("/");
    if (
      !uid ||
      !ns ||
      !name ||
      version !== "v1" ||
      ![ns, name].every((v) => /^[a-z0-9][a-z0-9.-]*$/.test(v))
    )
      continue;
    const deploy =
      group === "apps" && resource === "deployments" && (sre || review);
    if (
      !deploy &&
      !(
        (sre || (logs && r.logTargets?.includes(pin))) &&
        group === "core" &&
        resource === "pods"
      )
    )
      continue;
    links.push({
      name: ns + "/" + name,
      href: "/workloads/" + resource + "/" + ns + "/" + name,
      label: deploy ? "Open deployment" : "Open pod",
    });
  }
  if (!links.length) {
    if (logs || sre || review)
      return {
        message:
          "No compatible target. Check the selected resources and permissions. Logs require a single-container Pod and log access.",
      };
    links.push({ href: "/ai", label: "Open AI workspace", name: "Chat" });
  }
  const next =
    links[0].label === "Open pod" && !sre
      ? "Select recent log lines and choose Explain selection."
      : links[0].href === "/ai"
        ? "Choose your approved model."
        : sre
          ? "Choose Investigate with SRE."
          : "Choose Review change with AI to review live state.";
  const sizePending = BigInt(c.bytes) < BigInt(r.byteCeiling);
  const status = sizePending
    ? "Access confirmed. Check the transfer size in the preview. Your prompt and evidence may exceed the remaining budget."
    : "Ready for you.";
  return { message: `${status} ${next} ${balance}`, sizePending, links, until };
}

export function SetupChecklist({
  setup: a,
  pick,
  go,
}: {
  setup: Setup;
  pick: (choice: Choice) => void;
  go: (tab: string) => void;
}) {
  const {
    policy,
    connections,
    route,
    assignment,
    grant,
    model,
    active,
    verified,
    budget,
  } = a;
  const [check, setCheck] = useState<Check>();
  const [busy, setBusy] = useState(false);
  const [target, setTarget] = useState("");
  const [abort] = useState(() => new AbortController());
  useEffect(() => () => abort.abort(), [abort]);
  useEffect(() => {
    if (!check?.until) return;
    const timer = setTimeout(
      () =>
        setCheck({
          message: "Check again for current access and worker status.",
        }),
      Math.max(0, check.until - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [check]);
  if (!policy) return null;
  const keyed = !!route?.hasCredential;
  const canCheck = keyed && active && !!model && !a.localIssue;
  const local = isLocalProvider(route?.kind);
  const steps = [
    [
      "Connection",
      keyed,
      keyed ? "Key saved" : route ? "No shared key" : "Choose a connection",
      "Connections",
      keyed ? "View connection" : "Set up connection",
    ],
    [
      "Model",
      !!model && !a.localIssue,
      model || "Choose a model",
      "Routing",
      model ? "Change model" : "Find models",
    ],
    [
      "Budget",
      budget,
      budget ? "Window active" : "No active window",
      "Budgets",
      budget ? "View limits" : "Set limits",
    ],
    [
      "Access",
      active,
      active
        ? assignment?.agentId + " · v" + assignment?.agentRev
        : assignment
          ? "Check expiry or level"
          : grant
            ? "Choose assignment"
            : "No grant yet",
      "Cluster grants",
      grant ? "Review access" : "Choose access",
    ],
    [
      "Verification",
      verified,
      verified
        ? "Streaming verified"
        : a.localIssue
          ? "Check local setup"
          : !model
            ? "Choose model first"
            : local
              ? "Operator report needed"
              : !active
                ? "Needs access"
                : !budget
                  ? "Check limits"
                  : "Review before test",
      "Routing",
      verified
        ? "View report"
        : a.localIssue
          ? "Review setup"
          : local && model
            ? "View import steps"
            : "Verify model",
    ],
    [
      "First use",
      !!check?.links,
      !canCheck
        ? a.localIssue
          ? "Review local setup"
          : "Needs model and grant"
        : check?.links
          ? check.sizePending
            ? "Check preview size"
            : "Ready for you"
          : "Check your access",
      "",
      busy ? "Checking…" : "Check access",
    ],
  ] as const;
  async function checkNow(open = false) {
    if (!route || !policy || !grant || !assignment || busy) return;
    setBusy(true);
    setCheck(undefined);
    const opts = { signal: abort.signal, clusterId: policy.clusterId };
    try {
      const [result, ops] = await Promise.all([
        apiPost<Assessment>(
          "/v1/ai/admin/models/readiness",
          {
            grantId: grant.id,
            assignmentId: assignment.id || undefined,
            routeId: route.id,
            routeRev: route.revision,
            model,
            bindingId: policy.bindingId,
            policyRev: policy.revision,
            generation: policy.generation,
          },
          opts,
        ),
        apiGet<OperationsSnapshot>("/v1/ai/operations", opts),
      ]);
      abort.signal.throwIfAborted();
      const next = outcome(a, result.data, ops.data);
      setCheck(next);
      const link = next.links?.find((l) => l.href === target);
      if (open && link) window.location.assign(link.href);
      setTarget(link?.href ?? next.links?.[0]?.href ?? "");
    } catch (error) {
      if (!abort.signal.aborted)
        setCheck({
          message:
            error instanceof ApiError && error.reason === "ai_paused"
              ? "AI is paused. Check Operations before trying again."
              : error instanceof ApiError && error.status === 403
                ? "You do not have access. Check the grant audience, agent and target permissions."
                : "Unable to confirm readiness. Refresh settings and try again.",
        });
    } finally {
      if (!abort.signal.aborted) setBusy(false);
    }
  }
  const nextStep = steps.findIndex((step) => !step[1]);
  return (
    <details open className="border-b border-border-subtle px-3 py-3 sm:px-5">
      <summary className="cursor-pointer text-sm font-semibold">
        <span>AI setup</span>
        <span className="ml-2 text-xs font-normal text-text-secondary">
          {policy.clusterId} · {steps.filter((s) => s[1]).length} of 6 complete
        </span>
      </summary>
      <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1">
        {connections.length > 1 || (connections.length === 1 && !route) ? (
          <label>
            Shared connection
            <select
              className={input}
              value={route?.id ?? ""}
              onChange={(e) => {
                const c = connections.find(
                  (x) => x.id === e.currentTarget.value,
                );
                if (c) pick({ routeId: c.id, rev: c.revision, model: "" });
              }}
            >
              <option value="">Choose a connection</option>
              {connections.map((c) => (
                <option key={c.id} value={c.id}>
                  {connectionLabel(c)} · v{c.revision}
                </option>
              ))}
            </select>
          </label>
        ) : (
          route && (
            <strong>
              {providerNames[route.kind ?? ""] ?? route.kind} · v
              {route.revision}
            </strong>
          )
        )}
        {a.choices.length > 1 && (
          <label>
            Model and agent
            <select
              className={input}
              value={assignment?.id ?? ""}
              onChange={(e) => {
                const c = a.choices.find((x) => x.id === e.currentTarget.value);
                if (c)
                  pick({
                    ...a.choice,
                    model: c.model,
                    assignmentId: c.id,
                    limit: undefined,
                  });
              }}
            >
              <option value="">Choose assignment</option>
              {a.choices.map((c) => (
                <option key={c.id} value={c.id}>
                  {c.model} · {c.agentId} v{c.agentRev}
                </option>
              ))}
            </select>
          </label>
        )}
        <span className="text-xs text-text-secondary">
          Saved steps carry over when you return.
        </span>
      </div>
      <ol className="mt-3 grid gap-1.5 sm:grid-cols-2 lg:grid-cols-3 2xl:grid-cols-6">
        {steps.map(([title, done, note, tab, action], i) => (
          <li
            key={title}
            aria-current={i === nextStep ? "step" : undefined}
            className={
              "grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center rounded-lg border px-3 py-2 sm:flex sm:flex-col sm:items-start sm:p-3 " +
              (i === nextStep
                ? "border-accent/60 bg-accent/5"
                : "border-border-subtle")
            }
          >
            <span className="flex items-center gap-2 font-medium">
              <span
                className={
                  "inline-grid size-5 place-items-center rounded-full text-xs " +
                  (done
                    ? "bg-success/10 text-success"
                    : "bg-accent/10 text-accent")
                }
              >
                {done ? "✓" : i + 1}
              </span>
              {title}
            </span>
            <span className="col-start-1 mt-1 flex-1 text-xs text-text-secondary sm:mb-1">
              {note}
            </span>
            <button
              type="button"
              className="col-start-2 row-span-2 row-start-1 cursor-pointer py-2 pl-2 text-left text-sm font-medium text-accent hover:underline disabled:cursor-default disabled:text-text-muted sm:p-0"
              disabled={!tab && (!canCheck || busy)}
              onClick={() => (tab ? go(tab) : void checkNow())}
            >
              {action}
            </button>
          </li>
        ))}
      </ol>
      {check && (
        <div className="mt-3 flex flex-wrap items-center gap-3">
          <span role="status">{check.message}</span>
          {check.links && (
            <>
              <span>
                Before previewing, select {assignment?.agentId} v
                {assignment?.agentRev} and {model} for this connection.
              </span>
              {check.links.length > 1 && (
                <select
                  aria-label="First target"
                  className={input}
                  value={target}
                  onChange={(e) => setTarget(e.currentTarget.value)}
                >
                  {check.links.map((l) => (
                    <option key={l.href} value={l.href}>
                      {l.name}
                    </option>
                  ))}
                </select>
              )}
              <Button size="sm" onClick={() => void checkNow(true)}>
                {check.links.find((l) => l.href === target)?.label}
              </Button>
            </>
          )}
        </div>
      )}
    </details>
  );
}
