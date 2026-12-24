import type { AgentRevision, Connection, Tool } from "@/lib/ai-editors.ts";
import { ApiError, apiGet, apiPost, apiPut } from "@/lib/api.ts";
import { currentTarget } from "@/lib/cluster.ts";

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
  // Older grants pin a single model and revision directly.
  agentId?: string;
  agentRev?: number;
  model?: string;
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

interface EligibleModel {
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

interface Retention {
  days: number;
  revision: number;
}

export interface AISettings extends Preferences {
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

// Use the personal surface unless the caller explicitly requests administration.
// Pin all pages of a catalog to the same cluster, even during a session refresh.
export async function loadAISettings(
  signal: AbortSignal,
  admin = false,
): Promise<AISettings> {
  const { clusterId } = currentTarget();
  const get = async <T>(path: string) => {
    signal.throwIfAborted();
    const { data } = await apiGet<T>(path, { signal, clusterId });
    signal.throwIfAborted();
    return data;
  };
  async function catalog<T>(path: string) {
    const all: T[] = [];
    for (;;) {
      const page = await get<T[]>(`${path}?limit=100&offset=${all.length}`);
      all.push(...(page ?? []));
      if (!page || page.length < 100) return all;
    }
  }
  if (!admin) {
    const [prefs, connections, usage] = await Promise.all([
      get<Preferences>("/v1/ai/me/settings"),
      get<Connection[]>("/v1/ai/me/connections"),
      get<Usage>("/v1/ai/me/usage"),
    ]);
    return {
      ...prefs,
      models: prefs.models ?? [],
      connections: connections ?? [],
      agents: [],
      tools: [],
      capabilities: [],
      budgets: [],
      audit: [],
      policies: null,
      retention: null,
      usage,
    };
  }
  const [
    connections,
    policies,
    agents,
    tools,
    routing,
    budgets,
    retention,
    audit,
  ] = await Promise.all([
    get<Connection[]>("/v1/ai/admin/connections"),
    get<PolicySet>("/v1/ai/admin/policies"),
    catalog<AgentRevision>("/v1/ai/admin/agents"),
    catalog<Tool>("/v1/ai/admin/tools"),
    get<{ gatewayOnly: boolean; capabilities: ModelCapability[] }>(
      "/v1/ai/admin/models",
    ),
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
    agents,
    tools,
    capabilities: routing.capabilities ?? [],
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
) {
  return apiPut<PolicySet>(
    "/v1/ai/admin/policies",
    { ...policy, grants, operationId: crypto.randomUUID() },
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

export async function checkModel(
  { grantId, assignmentId }: EligibleModel,
  signal: AbortSignal,
) {
  const { data } = await apiPost<{ eligible: boolean }>(
    "/v1/ai/capabilities",
    { grantId, assignmentId },
    signal,
  );
  if (!data.eligible) throw new Error("Eligibility changed");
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
