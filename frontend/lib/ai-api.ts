import type { AgentRevision, Connection, Tool } from "@/lib/ai-editors.ts";
import {
  ApiError,
  api,
  apiDelete,
  apiGet,
  apiPost,
  apiPut,
} from "@/lib/api.ts";
import { currentTarget } from "@/lib/cluster.ts";
import { uuidv4 } from "@/lib/uuid.ts";
import {
  type AIContext,
  type AIIntent,
  contextRequest,
  normalizeContext,
  targetPin,
} from "@/src/lib/ai-context.ts";

export interface PolicyRule {
  effect: "allow" | "deny";
  actorIds?: string[];
  groups?: string[];
  namespaces: string[];
  targets: string[];
  profile: string;
  fields: string[];
  tools: string[];
  maxLevel?: number;
  strict: boolean;
  expiresAt: string;
}

export interface Assignment {
  defaultFor?: string[];
  autoReadWorkload?: boolean;
  id: string;
  agentId: string;
  agentRev: number;
  model: string;
  rules?: PolicyRule[];
}

export interface Grant {
  id: string;
  routeId: string;
  routeRev: number;
  rules: PolicyRule[];
  assignments?: Assignment[];
  workload?: {
    namespace: string;
    deployment: string;
    service?: string;
    serviceAccount: string;
    images: string[];
    maxReplicas: number;
    maxCpuMillis: number;
    maxMemoryBytes: number;
    ports: number[];
  };
  // Older grants pin a single model and revision directly.
  agentId?: string;
  agentRev?: number;
  model?: string;
}

export function builtinAgentName(id: string) {
  if (id === "general") return "General";
  if (id === "sre") return "SRE";
  if (id === "deployment") return "Deployment";
  if (id === "networking") return "Networking";
  if (id === "storage") return "Storage";
  if (id === "security") return "Security";
  if (id === "compliance") return "Compliance";
  if (id === "cost-optimization") return "Cost Optimization";
}

export interface PolicySet {
  clusterId: string;
  generation: string;
  bindingId: string;
  revision: number;
  grants: Grant[];
}

export interface Budget {
  id: string;
  startsAt: string;
  endsAt: string;
  calls: string;
  tokens: string;
  bytes: string;
  costMicros?: string;
  currency?: string;
}

interface AuditRow {
  id: string;
  actorId: string;
  approverId?: string;
  clusterId?: string;
  action: string;
  phase: string;
  verdict?: string;
  outcome?: string;
  operationId: string;
  occurredAt: string;
  model?: string;
  agentId?: string;
  agentRev?: number;
  routeId?: string;
  routeRev?: number;
  policyRev?: number;
  target?: string;
  tool?: string;
  inputTokens: number;
  outputTokens: number;
}

interface UsageCount {
  known: string;
  reserved: string;
  unknownAttempts: number;
}

export interface Usage {
  attempts: number;
  pending: number;
  uncertain: number;
  settled: number;
  bytes: UsageCount;
  inputTokens: UsageCount;
  outputTokens: UsageCount;
  costs: { currency: string; micros: UsageCount }[];
  unknownCostAttempts: number;
}

export interface ModelChoice {
  accessId: string;
  accessRev: number;
  routeId: string;
  routeRev: number;
  provider: string;
  model: string;
  endpoint: string;
  billing: "shared_credential" | "personal_key";
  dataScope: "chat" | "summaries";
  needsKey?: boolean;
  owned?: boolean;
  audience?: string[];
}
export interface ModelCatalog {
  governed: boolean;
  gatewayOnly: boolean;
  defaultRevision: number;
  defaultAccessId?: string;
  defaultAccessRev?: number;
  models: ModelChoice[];
}
export async function modelCatalog(clusterId: string, signal: AbortSignal) {
  const { data } = await apiGet<ModelCatalog>("/v1/ai/me/models", {
    signal,
    clusterId,
  });
  signal.throwIfAborted();
  if (
    typeof data?.governed !== "boolean" ||
    (!data.governed &&
      (!Array.isArray(data.models) ||
        !Number.isSafeInteger(data.defaultRevision)))
  )
    throw Error("Invalid model catalog");
  return data;
}
export function savedModel(catalog: ModelCatalog) {
  return catalog.models.find(
    (m) =>
      m.accessId === catalog.defaultAccessId &&
      m.accessRev === catalog.defaultAccessRev &&
      !m.needsKey,
  );
}
export async function selectModel(
  clusterId: string,
  signal: AbortSignal,
  revision: number,
  m: ModelChoice,
  key?: Connection,
) {
  const { data } = await apiPut<{ revision: number }>(
    "/v1/ai/me/default-model",
    {
      operationId: uuidv4(),
      revision,
      accessId: m.accessId,
      accessRev: m.accessRev,
      ...(key ? { routeId: key.id, routeRev: key.revision } : {}),
    },
    { clusterId, signal },
  );
  signal.throwIfAborted();
  if (!(data?.revision > revision)) throw Error("Default not confirmed");
  return data.revision;
}

export interface EligibleModel {
  reviewedEndpoint?: string;
  policyRev?: number;
  defaultFor?: string[];
  autoReadWorkload?: boolean;
  agentName?: string;
  grantId: string;
  assignmentId?: string;
  routeId: string;
  routeRev: number;
  model: string;
  agentId: string;
  agentRev: number;
  tools: string[];
  fields: string[];
  profile: string;
  strict: boolean;
  level: number;
  expiresAt: string;
}

interface ModelCapability {
  model: string;
  routeId: string;
  routeRev: number;
  observedAt: string;
  streaming: boolean | null;
  tools: boolean | null;
  structuredOutput: boolean | null;
  usageSupport: boolean | null;
  contextLimit: number | null;
}

interface Preferences {
  gatewayOnly: boolean;
  models: EligibleModel[];
  incomplete: boolean;
}

export interface ThreadSummary {
  id: string;
  agentId: string;
  agentRev: number;
  state: string;
}
export interface ThreadScope {
  simple?: boolean;
  clusterId: string;
  generation: string;
  namespaces: string[];
  targets: string[];
  tools: string[];
  fields: string[];
  profile: string;
  model: string;
  routeId: string;
  routeRev: number;
  expiresAt: string;
  since: string;
  until: string;
  maxBytes: number;
}
interface Message {
  role: string;
  content: string;
}
export type DiagnosticCode =
  | "access_denied"
  | "provider_unreachable"
  | "active_timeout"
  | "output_limit"
  | "unsafe_content"
  | "answer_too_large"
  | "scope_expired"
  | "delivery_uncertain";

export interface Investigation extends ThreadSummary {
  scalePreview?: number;
  workloadGrantId?: string;
  workloadAssignmentId?: string;
  diagnosticCode?: DiagnosticCode;
  requestId?: string;
  contextOmitted?: boolean;
  reason?:
    | "selection_unavailable"
    | "active_timeout"
    | "output_limit"
    | "output_filtered";
  outputTokenLimit?: number;
  // With timingV2, scope.expiresAt limits authorization independently of
  // the optional active-time budget and any pending approval.
  timingV2?: boolean;
  activeDeadline?: string;
  pausedSeconds?: number;
  approvalExpiresAt?: string;
  idleExpiresAt?: string;
  intent?: AIIntent;
  target?: string;
  jobId: string;
  level?: number;
  temporary: boolean;
  canFollowUp: boolean;
  messages?: Message[];
  scope: ThreadScope;
  evidence?: {
    id: string;
    kind: string;
    target: string;
    text: string;
    observedAt: string;
    truncated: boolean;
    incomplete: boolean;
  }[];
  digest?: string;
  strict?: boolean;
  preview?: { messages: Message[]; tools?: unknown[]; maxOutputTokens: number };
}

export function validThread(id: string) {
  return (
    /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/.test(id) &&
    id !== "00000000-0000-0000-0000-000000000000"
  );
}

export interface WorkloadChoice {
  grantId: string;
  assignmentId?: string;
  level: number;
  model: string;
  workload: NonNullable<Grant["workload"]>;
}

export interface AIPlanItem {
  operationId: string;
  verb: "create" | "update" | "scale";
  scale?: { current: number; desired: number };
  target: string;
  uid?: string;
  resourceVersion?: string;
  expectedAbsence: boolean;
  ownership: string;
  request: Record<string, unknown>;
  dryRun?: Record<string, unknown>;
  diff: Record<string, unknown>;
  risks: string[];
}

export interface AIPlan {
  id: string;
  operationId: string;
  revision: number;
  digest: string;
  clusterId: string;
  generation: string;
  agentId: string;
  agentRev: number;
  policyRev: number;
  createdAt: string;
  expiresAt: string;
  advisory: boolean;
  approvalEligible: boolean;
  items: AIPlanItem[];
  observations: string[];
  predictions: string[];
}

export interface AIOperation {
  operationId: string;
  planId: string;
  clusterId: string;
  generation: string;
  items: { operationId: string; status: string; receiptId?: string }[];
}

export interface AIVerification {
  operationId: string;
  items: {
    operationId: string;
    status: string;
    observedGeneration?: number;
    generation?: number;
    availableReplicas?: number;
    desiredReplicas?: number;
  }[];
}

// Manifest bytes are accepted only by preview. Approval is bound to a
// server-held snapshot and one operation ID, even across token refresh.
export function changeAPI(clusterId: string, signal: AbortSignal) {
  const opts = { clusterId, signal };
  const path = (kind: "plans" | "operations", id: string) => {
    if (!validThread(id)) throw new Error("Invalid change ID");
    return `/v1/ai/${kind}/${id}`;
  };
  return {
    choices: async () =>
      (
        await apiGet<{
          generation: string;
          choices: WorkloadChoice[];
          incomplete: boolean;
        }>("/v1/ai/workloads", opts)
      ).data,
    previewScale: async (
      id: string,
      jobId: string,
      threadRevision: number,
      replicas: number,
    ) => {
      if (
        !validThread(id) ||
        !validThread(jobId) ||
        !Number.isSafeInteger(threadRevision) ||
        threadRevision < 1 ||
        !Number.isInteger(replicas) ||
        replicas < 0 ||
        replicas > 2147483647
      )
        throw new Error("Invalid scale draft");
      return (
        await apiPost<AIPlan>(
          `/v1/ai/investigations/${id}/scale-preview`,
          { operationId: uuidv4(), jobId, threadRevision, draft: { replicas } },
          opts,
        )
      ).data;
    },
    preview: async (
      choice: WorkloadChoice,
      generation: string,
      yaml: string,
      expectedTarget?: string,
    ) =>
      (
        await apiPost<AIPlan>(
          "/v1/ai/plans",
          {
            operationId: uuidv4(),
            grantId: choice.grantId,
            assignmentId: choice.assignmentId,
            generation,
            yaml,
            expectedTarget,
          },
          opts,
        )
      ).data,
    read: async (id: string) =>
      (await apiGet<AIPlan>(path("plans", id), opts)).data,
    approve: async (id: string, digest: string, operationId: string) =>
      (
        await apiPost<{ operationId: string }>(
          `${path("plans", id)}/approve`,
          { digest, operationId },
          opts,
        )
      ).data,
    reject: async (id: string, digest: string) =>
      (await apiPost(`${path("plans", id)}/reject`, { digest }, opts)).data,
    operation: async (id: string) =>
      (await apiGet<AIOperation>(path("operations", id), opts)).data,
    verify: async (id: string) =>
      (await apiGet<AIVerification>(`${path("operations", id)}/verify`, opts))
        .data,
  };
}

export function investigationAPI(clusterId: string, signal: AbortSignal) {
  const opts = { clusterId, signal };
  const root = "/v1/ai/investigations";
  function thread(id: string) {
    if (!validThread(id)) throw new Error("Invalid investigation");
    return `${root}/${id}`;
  }
  const write = async <T>(path: string, body: object) =>
    (await apiPost<T>(path, { ...body, operationId: uuidv4() }, opts)).data;
  return {
    models: async (context?: AIContext) =>
      (
        await api<Preferences>("/v1/ai/me/settings", {
          ...opts,
          method: "GET",
          headers: context
            ? {
                "X-AI-Target": targetPin(context.target),
                "X-AI-Generation": context.target.generation,
              }
            : undefined,
        })
      ).data,
    detail: async (id: string) =>
      (await apiGet<Investigation>(thread(id), opts)).data,
    history: async (query: string) =>
      (
        await (query
          ? apiPost<ThreadSummary[]>(`${root}/search`, { query }, opts)
          : apiGet<ThreadSummary[]>(root, opts))
      ).data ?? [],
    startRead: (
      model: ModelChoice,
      defaultRevision: number,
      message: string,
      temporary: boolean,
      context?: AIContext,
    ) => {
      const pin = currentTarget();
      const checked =
        context && normalizeContext(context.target, context.intent, pin);
      if (
        pin.clusterId !== clusterId ||
        (context &&
          (checked?.intent !== "investigate" ||
            model.dataScope !== "summaries"))
      )
        throw new ApiError(409, 409, "Investigation context changed");
      return write<{ id: string }>(root, {
        accessId: model.accessId,
        accessRev: model.accessRev,
        defaultRevision,
        message,
        temporary,
        ...(checked
          ? {
              intent: "investigate",
              target: targetPin(checked.target),
              generation: checked.target.generation,
            }
          : { intent: "chat" }),
      });
    },
    start: (
      model: EligibleModel,
      message: string,
      temporary: boolean,
      context?: AIContext,
      memoryId?: string,
    ) => {
      if (
        memoryId !== undefined &&
        (!temporary ||
          !validThread(memoryId) ||
          !model.fields?.includes("memory"))
      )
        throw new ApiError(
          403,
          403,
          "Memory requires an eligible temporary investigation",
        );
      const pin = currentTarget();
      const checked =
        context && normalizeContext(context.target, context.intent, pin);
      const request = checked && contextRequest(checked, model);
      if (context && (!request || pin.clusterId !== clusterId))
        throw new ApiError(409, 409, "Investigation context changed");
      return write<{ id: string }>(root, {
        grantId: model.grantId,
        policyRev: model.policyRev,
        assignmentId: model.assignmentId,
        message,
        temporary,
        ...(memoryId ? { memoryId } : {}),
        ...request,
      });
    },
    message: (view: Investigation, message: string, pod?: string) =>
      write(`${thread(view.id)}/messages`, {
        jobId: view.jobId,
        message,
        ...(pod ? { tool: "logs", target: pod } : {}),
      }),
    resume: (view: Investigation) =>
      write(`${thread(view.id)}/messages`, { jobId: view.jobId, resume: true }),
    approve: (view: Investigation) =>
      write(`${thread(view.id)}/consents`, {
        jobId: view.jobId,
        digest: view.digest,
      }),
    stop: (id: string) => write(`${thread(id)}/stop`, {}),
    remove: (id: string) => apiDelete(thread(id), opts),
  };
}

interface Retention {
  days: number;
  revision: number;
}

export interface ReviewedModel {
  grantId: string;
  assignmentId?: string;
  policyRev: number;
}

export interface AISettings extends Preferences {
  reviewed?: ReviewedModel[];
  modelError?: string;
  usageError?: string;
  connections: Connection[];
  agents: AgentRevision[];
  tools: Tool[];
  capabilities: ModelCapability[];
  policies: PolicySet | null;
  budgets: Budget[];
  retention: Retention | null;
  audit: AuditRow[];
  usage: Usage | null;
}

// Rate limits and service failures must not prevent revocation of a personal
// credential. Authentication, scope changes and cancellation still fail closed.
function temporaryFailure(error: unknown) {
  if (error instanceof ApiError)
    return (
      error.reason !== "scope_changed" &&
      (error.status === 429 || error.status >= 500)
    );
  return error instanceof TypeError && error.name !== "AbortError";
}

async function personalSection<T>(request: Promise<T>, section: string) {
  try {
    return { data: await request, error: undefined };
  } catch (error) {
    if (!temporaryFailure(error)) throw error;
    const retry =
      error instanceof ApiError && error.status === 429
        ? "Wait a moment before refreshing."
        : "Refresh to try again.";
    return { data: null, error: `${section} is unavailable. ${retry}` };
  }
}

export async function adminCatalogPage<K extends "agents" | "tools">(
  kind: K,
  clusterId: string,
  offset: number,
  signal: AbortSignal,
): Promise<AISettings[K]> {
  signal.throwIfAborted();
  const { data } = await apiGet<AISettings[K]>(
    `/v1/ai/admin/${kind}?limit=100&offset=${offset}`,
    { signal, clusterId },
  );
  signal.throwIfAborted();
  return data ?? [];
}

// Use the personal surface unless the caller explicitly requests administration.
// Pin all pages of a catalog to the same cluster, even during a session refresh.
export async function loadAISettings(
  signal: AbortSignal,
  admin = false,
  clusterId = currentTarget().clusterId,
): Promise<AISettings> {
  const get = async <T>(path: string) => {
    signal.throwIfAborted();
    const { data } = await apiGet<T>(path, { signal, clusterId });
    signal.throwIfAborted();
    return data;
  };
  if (!admin) {
    const [prefs, connections, usage] = await Promise.all([
      personalSection(get<Preferences>("/v1/ai/me/settings"), "Model access"),
      get<Connection[]>("/v1/ai/me/connections"),
      personalSection(get<Usage>("/v1/ai/me/usage"), "Usage"),
    ]);
    signal.throwIfAborted();
    return {
      gatewayOnly: prefs.data?.gatewayOnly ?? true,
      incomplete: prefs.data?.incomplete ?? false,
      models: prefs.data?.models ?? [],
      modelError: prefs.error,
      usageError: usage.error,
      connections: connections ?? [],
      agents: [],
      tools: [],
      capabilities: [],
      budgets: [],
      audit: [],
      policies: null,
      retention: null,
      usage: usage.data,
    };
  }
  const [connections, policies, routing, budgets, retention, audit] =
    await Promise.all([
      get<Connection[]>("/v1/ai/admin/connections"),
      get<PolicySet>("/v1/ai/admin/policies"),

      get<{
        gatewayOnly: boolean;
        capabilities: ModelCapability[];
        reviewed?: ReviewedModel[];
      }>("/v1/ai/admin/models"),
      get<Budget[]>("/v1/ai/admin/budgets"),
      get<Retention>("/v1/ai/admin/retention"),
      get<AuditRow[]>("/v1/ai/admin/audit"),
    ]);
  if (policies.clusterId !== clusterId) throw new Error("Cluster changed");
  return {
    connections: connections ?? [],
    gatewayOnly: routing.gatewayOnly,
    models: [],
    incomplete: false,
    policies,
    agents: [],
    tools: [],
    capabilities: routing.capabilities ?? [],
    reviewed: routing.reviewed ?? [],
    budgets: budgets ?? [],
    retention,
    audit: audit ?? [],
    usage: null,
  };
}

export function replaceGrants(
  policy: PolicySet,
  grants: Grant[],
  signal: AbortSignal,
  guidedGrant?: string,
) {
  return apiPut<PolicySet>(
    "/v1/ai/admin/policies",
    { ...policy, grants, operationId: uuidv4(), guidedGrant },
    { signal, clusterId: policy.clusterId },
  );
}

export function createBudget(
  policy: PolicySet,
  budget: Budget,
  signal: AbortSignal,
) {
  return apiPost<Budget>(
    "/v1/ai/admin/budgets",
    { ...budget, bindingId: policy.bindingId },
    { signal, clusterId: policy.clusterId },
  );
}

export function changeRetention(next: Retention, signal: AbortSignal) {
  return apiPut<Retention>("/v1/ai/admin/retention", next, signal);
}

export async function checkModel(expected: EligibleModel, signal: AbortSignal) {
  // A policy replacement can retain the same grant and assignment IDs.
  // The audited settings read rechecks eligibility and returns the effective
  // model and permissions, unlike a boolean eligibility response.
  const { data, error } = await personalSection(
    apiGet<Preferences>("/v1/ai/me/settings", signal).then(
      (response) => response.data,
    ),
    "Model access",
  );
  signal.throwIfAborted();
  if (error) return error;
  const current = data?.models?.find(
    (m) =>
      m.grantId === expected.grantId &&
      m.assignmentId === expected.assignmentId,
  );
  if (
    !current ||
    current.policyRev !== expected.policyRev ||
    current.autoReadWorkload !== expected.autoReadWorkload ||
    current.routeId !== expected.routeId ||
    current.routeRev !== expected.routeRev ||
    current.agentId !== expected.agentId ||
    current.agentRev !== expected.agentRev ||
    current.model !== expected.model ||
    current.profile !== expected.profile ||
    current.strict !== expected.strict ||
    current.level !== expected.level ||
    current.expiresAt !== expected.expiresAt ||
    !(Date.parse(current.expiresAt) > Date.now()) ||
    JSON.stringify(current.fields) !== JSON.stringify(expected.fields) ||
    JSON.stringify(current.tools) !== JSON.stringify(expected.tools)
  )
    return "Model access changed. Refresh to review the current options before selecting a model.";
  return null;
}

// Never render arbitrary API or upstream error detail. It can include inputs.
export function settingsError(error: unknown) {
  if (error instanceof ApiError) {
    if (error.reason === "budget_exceeded")
      return "AI budget exhausted. Review usage and the current budget window.";
    switch (error.status) {
      case 400:
        return "The server rejected this configuration. Check required fields, limits and revisions.";
      case 401:
        return "Your session ended. Sign in again.";
      case 403:
        return "Access denied. Check your permissions and cluster grants.";
      case 404:
        return "AI is disabled on this installation or the requested item is unavailable.";
      case 409:
        return "The configuration changed. Refresh and review the latest revision before trying again.";
      case 429:
        return "Too many requests. Wait a moment and try again.";
    }
  }
  if (typeof navigator !== "undefined" && navigator.onLine === false)
    return "You are offline. Reconnect and try again.";
  return "AI settings are unavailable. Check your connection and try again.";
}

export interface MonitorConfig {
  identityId: string;
  grantId: string;
  assignmentId: string;
  target: string;
  source: string;
  severity: string;
  fields: string[];
  unattended: boolean;
  cooldownSeconds: number;
  queueSeconds: number;
  maintenance: { startMinute: number; endMinute: number }[];
  destinations: string[];
  audience: string;
  budget: {
    bytes: number;
    inputTokens: number;
    outputTokens: number;
    costMicros: number;
    currency: string;
    bytesKnown: boolean;
    inputKnown: boolean;
    outputKnown: boolean;
    costKnown: boolean;
  };
  collection?: {
    mode: string;
    intervalSeconds: number;
    maxSeconds: number;
    windowSeconds?: number;
    sampleEvery?: number;
    maxLines?: number;
    maxBytes?: number;
  };
  delivery?: { incident: boolean; channelId?: string; recipientId?: string };
}

interface MonitorStatus {
  id: string;
  state: string;
  revision: number;
  collectionStatus?: { result: string; nextAt: string; windowEnd?: string };
}
export interface MonitorView extends MonitorStatus {
  ownerId: string;
  clusterId: string;
  runs?: string[] | null;
  config?: MonitorConfig;
  preview?: {
    targets: string[];
    agentId: string;
    agentRev: number;
    model: string;
    routeId: string;
    routeRev: number;
    profile: string;
    policyRev: number;
    expiresAt: string;
    requiresApproval: boolean;
    prompt: string;
    calls: number;
  };
}

export interface MonitorFinding {
  jobId: string;
  monitorId: string;
  revision: number;
  generation: string;
  target: string;
  status: string;
  source: string;
  observedAt: string;
  expiresAt: string;
  prompt: string;
  finding: string;
  held: boolean;
  approved: boolean;
}

export interface CanaryStatus {
  requested: boolean;
  state: "locked" | "ready" | "running" | "stopped";
  reason?: string;
  operationId?: string;
}

export interface OperationsSnapshot {
  canary?: CanaryStatus;
  simulation?: boolean;
  activityLimited?: boolean;
  clusterId: string;
  generation: string;
  admin: boolean;
  paused: boolean;
  monitoring: boolean;
  pressure: {
    observedAt?: string;
    lastWorkerAt: string;
    lastInteractiveWorkerAt?: string;
    stale: boolean;
    unavailable: boolean;
    kubernetesPressure: boolean;
    paused: boolean;
    recovering: boolean;
    cpuBusy: number;
    memoryAvailable: number;
    processRSSBytes: number;
    ioWait: number;
    dbP95Ms: number;
  } | null;
  usage: Usage | null;
  backlog: number;
  dropped: number;
  jobs: { id: string; state: string; pool: string; expiresAt: string }[];
  approvals: {
    id: string;
    monitorId?: string;
    revision?: number;
    expiresAt: string;
    kind: "monitor" | "transfer" | "plan";
  }[];
  monitors: MonitorStatus[];
  findings: {
    id: string;
    monitorId: string;
    revision: number;
    state: string;
    observedAt: string;
  }[];
  providers: { routeId: string; state: string; observedAt: string }[];
  submittedWrites: {
    id: string;
    planId?: string;
    state: string;
    submittedAt: string;
  }[];
  audit: { action: string; outcome: string; at: string }[];
}

export interface SimulationRequest {
  generation: string;
  revision: number;
  asOf: string;
  limits: {
    effect: "scale-up";
    minReplicas: number;
    maxReplicas: number;
    delta: number;
    cpuThreshold: number;
    cooldownSeconds: number;
    maxAttempts: number;
    healthDeadlineSeconds: number;
    windowStart: string;
    windowEnd: string;
    expiresAt: string;
  };
  observation: {
    uid: string;
    resourceVersion: string;
    health: string;
    controller: string;
    observedAt: string;
    replicas: number;
    cpuPercent?: number | null;
    attempts: number;
    activeOperations: number;
    lastAttemptAt?: string | null;
  };
}

export interface SimulationResult {
  id: string;
  trial: {
    asOf: string;
    rule: SimulationRequest["limits"] & {
      namespace: string;
      name: string;
      uid: string;
      identityId: string;
    };
    observation: SimulationRequest["observation"];
    verdict: {
      outcome: "eligible" | "blocked" | "no-op";
      targetReplicas: number;
      checks: { name: string; passed: boolean }[];
    };
  };
}

export function operationsAPI(clusterId: string, signal: AbortSignal) {
  const opts = { clusterId, signal };
  const monitors = "/v1/ai/monitors";
  function checked(id: string) {
    if (!validThread(id)) throw new Error("Invalid AI identifier");
    return id;
  }
  return {
    snapshot: async () =>
      (await apiGet<OperationsSnapshot>("/v1/ai/operations", opts)).data,
    stopCanary: async () =>
      (await apiPost<CanaryStatus>("/v1/ai/admin/remediation/stop", {}, opts))
        .data,
    pause: async (paused: boolean) =>
      (
        await apiPost<{
          paused: boolean;
          canceled: number;
          submittedWrites: OperationsSnapshot["submittedWrites"];
        }>(paused ? "/v1/ai/admin/pause" : "/v1/ai/admin/resume", {}, opts)
      ).data,
    monitor: async (id: string) =>
      (await apiGet<MonitorView>(`${monitors}/${checked(id)}`, opts)).data,
    simulate: async (id: string, input: SimulationRequest) =>
      (
        await apiPost<SimulationResult>(
          `/v1/ai/admin/monitors/${checked(id)}/simulate`,
          input,
          opts,
        )
      ).data,
    draft: async (config: MonitorConfig) =>
      (await apiPost<MonitorView>(monitors, config, opts)).data,
    activate: async ({ id, revision }: MonitorView) =>
      (
        await api<MonitorView>(`${monitors}/${checked(id)}`, {
          ...opts,
          method: "PATCH",
          body: JSON.stringify({ action: "activate", revision }),
        })
      ).data,
    disable: async ({ id, revision }: MonitorView) =>
      apiPost(`${monitors}/${checked(id)}/disable`, { revision }, opts),
    finding: async (id: string) =>
      (await apiGet<MonitorFinding>(`/v1/ai/findings/${checked(id)}`, opts))
        .data,
    approve: async ({ jobId, monitorId, revision }: MonitorFinding) =>
      apiPost(
        monitors +
          "/" +
          checked(monitorId) +
          "/runs/" +
          checked(jobId) +
          "/approve",
        { revision },
        opts,
      ),
  };
}
