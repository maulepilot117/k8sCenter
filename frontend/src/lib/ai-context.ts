import type { EligibleModel } from "@/lib/ai-api.ts";
import { validThread } from "@/lib/ai-id.ts";
import { currentTarget, UNKNOWN_GENERATION } from "@/lib/cluster.ts";
import { apiResourceForKind } from "@/lib/constants.ts";
import { laterThan, logLineTimestamp } from "@/lib/stream-state.ts";

// A specialist action selects one native read. Its wire intent remains
// investigate, and the server independently enforces the grant and object UID.
export const analysisActions = {
  findings: {
    label: "Review findings",
    resources: ["vulnerabilityreports"],
    question:
      "Review the authorized vulnerability counts. Which risks need investigation first?",
  },
  "helm-summary": {
    label: "Review Helm workload",
    resources: ["deployments", "helmreleases"],
    question:
      "Review this Helm workload for readiness issues. Identify missing evidence before suggesting a change.",
  },
  backup: {
    label: "Review backup",
    resources: ["backups"],
    question:
      "Check this backup for incomplete coverage. Identify what still needs restore testing.",
  },
  "change-history": {
    label: "Review changes",
    resources: [
      "deployments",
      "replicasets",
      "daemonsets",
      "statefulsets",
      "services",
    ],
    question:
      "Review the live change metadata and explain which changes need verification.",
  },
  "resource-requests": {
    label: "Review resource requests",
    resources: ["pods"],
    question:
      "Review app container CPU and memory requests. Label missing usage and pricing data and avoid unsupported savings estimates.",
  },
};
export type AnalysisAction = keyof typeof analysisActions;
export type AIIntent =
  | "investigate"
  | "explain-selection"
  | "review-change"
  | AnalysisAction;
export function isAnalysis(intent: AIIntent): intent is AnalysisAction {
  return Object.hasOwn(analysisActions, intent);
}
type Registration = { clusterId: string; generation: string };
export interface TargetRef extends Registration {
  group: string;
  version: string;
  resource: string;
  namespace: string;
  name: string;
  uid: string;
  since?: string;
  until?: string;
}
export interface AIContext {
  target: TargetRef;
  intent: AIIntent;
}

const groups = new Map([
  ["vulnerabilityreports", "aquasecurity.github.io"],
  ["helmreleases", "helm.toolkit.fluxcd.io"],
  ["backups", "velero.io"],
  ["pods", "core"],
  ["services", "core"],
  ["endpointslices", "discovery.k8s.io"],
  ["networkpolicies", "networking.k8s.io"],
  ["persistentvolumeclaims", "core"],
  ["configmaps", "core"],
  ["deployments", "apps"],
  ["replicasets", "apps"],
  ["statefulsets", "apps"],
  ["daemonsets", "apps"],
  ["jobs", "batch"],
  ["cronjobs", "batch"],
]);

// Copy only a reviewed native pin. Never spread a Kubernetes object or
// arbitrary event detail into the panel, an API request, or browser history.
export function makeTarget(
  pin: Registration,
  kind: string,
  namespace: string,
  name: string,
  uid?: string,
): TargetRef | null {
  if (typeof kind !== "string") return null;
  const resource = apiResourceForKind(kind);
  const group = groups.get(resource);
  if (
    !group ||
    !pin.clusterId ||
    !pin.generation ||
    pin.generation === UNKNOWN_GENERATION ||
    !uid ||
    ![namespace, name, uid].every(
      (v) => typeof v === "string" && /^[a-zA-Z0-9._-]{1,253}$/.test(v),
    )
  )
    return null;
  return {
    clusterId: pin.clusterId,
    generation: pin.generation,
    group,
    version:
      resource === "vulnerabilityreports"
        ? "v1alpha1"
        : resource === "helmreleases"
          ? "v2"
          : "v1",
    resource,
    namespace,
    name,
    uid,
  };
}

function timeRange(since: string, until: string) {
  const first = logLineTimestamp(`${since} `);
  const last = logLineTimestamp(`${until} `);
  if (
    !first ||
    !last ||
    !since.endsWith("Z") ||
    /\s/.test(since) ||
    !until.endsWith("Z") ||
    /\s/.test(until) ||
    since.length > 30 ||
    until.length > 30 ||
    laterThan(first, last) ||
    !Number.isFinite(Date.parse(since)) ||
    !Number.isFinite(Date.parse(until))
  )
    return null;
  return { since, until };
}

// The native collector withholds results touching its 200-line read ceiling.
export const maxSelectedLines = 199;
export const unavailableLogMessage =
  "The selected logs are unavailable. Select fewer or newer lines from the last hour.";

// The API returns a bounded tail from the first whole second onward.
// Recheck age when submitting, even if the composer has stayed open.
export function logSelectionUnavailable(
  since: string,
  lines: readonly { raw: string }[] = [],
  now = Date.now(),
) {
  const start = Date.parse(since);
  if (!Number.isFinite(start) || start < now - 3_600_000) return true;
  const boundary = lines.at(-maxSelectedLines - 1);
  const stamp = boundary && logLineTimestamp(boundary.raw);
  return !!stamp && stamp[0] >= since.slice(0, 19);
}

// Use only the timestamps Kubernetes prepended. Keep nanoseconds intact so
// two lines within one millisecond never expand to the entire millisecond.
export function logWindow(
  lines: readonly { raw: string }[],
  first: number,
  last: number,
) {
  if (
    !Number.isInteger(first) ||
    !Number.isInteger(last) ||
    first < 0 ||
    last >= lines.length ||
    last < first ||
    last - first >= maxSelectedLines
  )
    return null;
  let since = "",
    until = "";
  for (let i = first; i <= last; i++) {
    const raw = lines[i].raw;
    const separator = raw.indexOf(" ");
    if (separator < 0 || separator > 30) return null;
    const stamp = raw.slice(0, separator);
    if (!timeRange(until || stamp, stamp) || /[\r\n]/.test(raw)) return null;
    since ||= stamp;
    until = stamp;
  }
  return { since, until };
}

export function normalizeContext(
  source: TargetRef,
  intent: AIIntent,
  pin: Registration,
): AIContext | null {
  if (
    !source ||
    source.clusterId !== pin.clusterId ||
    source.generation !== pin.generation
  )
    return null;
  const target = makeTarget(
    pin,
    source.resource,
    source.namespace,
    source.name,
    source.uid,
  );
  if (
    !target ||
    source.group !== target.group ||
    source.version !== target.version
  )
    return null;
  if (intent === "explain-selection") {
    if (
      target.resource !== "pods" ||
      typeof source.since !== "string" ||
      typeof source.until !== "string"
    )
      return null;
    const range = timeRange(source.since, source.until);
    return range ? { target: { ...target, ...range }, intent } : null;
  }
  if (source.since !== undefined || source.until !== undefined) return null;
  if (isAnalysis(intent)) {
    return target.uid !== "absent" &&
      analysisActions[intent].resources.includes(target.resource)
      ? { intent, target }
      : null;
  }
  if (
    ["vulnerabilityreports", "helmreleases", "backups"].includes(
      target.resource,
    )
  )
    return null;
  if (
    intent === "investigate" ||
    (intent === "review-change" &&
      ["deployments", "services"].includes(target.resource))
  )
    return { intent, target };
  return null;
}

export const investigationEvent = "kc:open-investigation";

export function openInvestigation(target: TargetRef, intent: AIIntent): void {
  const detail = normalizeContext(target, intent, currentTarget());
  if (detail)
    window.dispatchEvent(new CustomEvent(investigationEvent, { detail }));
}

export function usesGraph(resource: string) {
  return resource === "deployments" || resource === "pods";
}

const infrastructureTools = new Map([
  ["services", "connectivity"],
  ["endpointslices", "connectivity"],
  ["networkpolicies", "network-policy"],
  ["persistentvolumeclaims", "volume"],
]);

export function targetPin(t: TargetRef) {
  return [t.group, t.version, t.resource, t.namespace, t.name, t.uid].join("/");
}

// Select only within the caller's already filtered catalog. Keep legacy
// ordering when there is no applicable default. Explicit choices win.
export function defaultModelIndex(
  models: EligibleModel[],
  context?: AIContext,
) {
  if (!context)
    return Math.max(
      0,
      models.findIndex((m) => m.defaultFor?.includes("general")),
    );
  let fallback = 0;
  for (const [index, model] of models.entries()) {
    const request = contextRequest(context, model);
    if (!request) continue;
    const purpose =
      context.intent !== "investigate"
        ? context.intent
        : request.tool === "dependency-graph"
          ? "workload"
          : request.tool;
    if (!model.defaultFor?.includes(purpose)) continue;
    // Metadata can match the same resource as an infrastructure check.
    // Continue looking for its more specific default before falling back.
    if (purpose !== "metadata") return index;
    fallback = index;
  }
  return fallback;
}

export function contextRequest(
  { target: t, intent }: AIContext,
  model: Pick<
    EligibleModel,
    | "tools"
    | "fields"
    | "profile"
    | "level"
    | "agentId"
    | "assignmentId"
    | "defaultFor"
  >,
) {
  const allows = (tool: string, field: string) =>
    model.tools?.includes(tool) && model.fields?.includes(field);
  if (!(model.level >= 1)) return null;
  const pin = {
    generation: t.generation,
    intent,
    target: targetPin(t),
  };
  if (isAnalysis(intent)) {
    if (
      t.uid === "absent" ||
      !analysisActions[intent].resources.includes(t.resource) ||
      !allows(intent, "check")
    )
      return null;
    return { ...pin, intent: "investigate" as const, tool: intent };
  }
  if (intent === "explain-selection") {
    return t.since &&
      t.until &&
      allows("logs", "logs") &&
      ["balanced", "extended"].includes(model.profile)
      ? { ...pin, tool: "logs", since: t.since, until: t.until }
      : null;
  }
  if (intent === "investigate" && usesGraph(t.resource)) {
    const approved =
      model.agentId === "sre" ||
      (validThread(model.agentId) &&
        validThread(model.assignmentId ?? "") &&
        model.defaultFor?.includes("workload"));
    return approved && allows("dependency-graph", "graph")
      ? { ...pin, tool: "dependency-graph" }
      : null;
  }
  const tool = infrastructureTools.get(t.resource);
  if (intent === "investigate" && tool && allows(tool, "check"))
    return { ...pin, tool };
  if (intent === "review-change") {
    if (model.level < 2) return null;
    if (t.resource === "deployments" && allows("deployment-status", "status"))
      return { ...pin, tool: "deployment-status" };
  }
  return allows("metadata", "metadata") ? { ...pin, tool: "metadata" } : null;
}

export function questionFor({ target, intent }: AIContext) {
  if (isAnalysis(intent)) return analysisActions[intent].question;
  if (intent === "explain-selection")
    return "Explain these log lines. What should I check next?";
  if (intent === "review-change")
    return "What could be affected by a change to this resource? Identify missing evidence and checks before applying.";
  return usesGraph(target.resource)
    ? "Investigate this workload. Explain likely causes, missing dependencies and next checks."
    : "Explain this resource and identify what to check next.";
}
