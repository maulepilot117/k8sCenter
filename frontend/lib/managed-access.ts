import { ApiError, api } from "./api.ts";

export type Target = {
  id: string;
  generation: string;
  revision: number;
  status: string;
  namespaces: string[];
};
type Rule = {
  resource: string;
  group: string;
  subresource: string;
  verbs: string[];
};
type Permissions = {
  id: string;
  generation: string;
  revision: number;
  namespace: string;
  rules: Rule[] | null;
  complete: boolean;
};
export const resources = [
  "pods",
  "services",
  "deployments",
  "replicasets",
  "statefulsets",
  "daemonsets",
] as const;
export type Resource = (typeof resources)[number];
export type Workload = {
  metadata: {
    namespace: string;
    name: string;
    resourceVersion: string;
    uid: string;
  };
  spec?: { replicas?: number };
  status?: { phase?: string; readyReplicas?: number; numberReady?: number };
};
export type Scope = { target: Target; namespace: string; kind: Resource };
export function failure(e: unknown) {
  if (e instanceof ApiError) {
    if (e.reason === "membership_renewal_required")
      return "Your directory membership expired. Sign out and sign in again.";
    if (e.status === 401)
      return "Your session changed. Sign in again before continuing.";
    if (e.status === 403)
      return "Access denied. Refresh your assignments or contact an administrator.";
    return e.body?.error?.message ?? e.detail ?? "Request unavailable.";
  }
  return "Could not verify access. Refresh and try again.";
}
function locationFor({ target: t, namespace, kind }: Scope) {
  if (
    !t.id ||
    !t.generation ||
    t.status !== "ready" ||
    !t.namespaces.includes(namespace) ||
    !namespace ||
    !resources.includes(kind)
  )
    throw new Error("Invalid scope");
  const base = "/v1/access/targets/" + encodeURIComponent(t.id);
  return {
    base,
    path: base + "/namespaces/" + encodeURIComponent(namespace) + "/" + kind,
    opts: {
      clusterId: t.id,
      headers: { "X-Cluster-Generation": t.generation },
    },
  };
}
export async function loadWorkloads(scope: Scope, signal: AbortSignal) {
  const { target: t, namespace, kind } = scope;
  const { base, path, opts } = locationFor(scope);
  const { data: p } = await api<Permissions>(
    base + "/permissions?namespace=" + encodeURIComponent(namespace),
    { ...opts, signal },
  );
  if (
    !p.complete ||
    p.id !== t.id ||
    p.generation !== t.generation ||
    p.revision !== t.revision ||
    p.namespace !== namespace
  ) {
    throw new ApiError(
      409,
      409,
      "Permissions changed or are incomplete. Refresh your assignments.",
    );
  }
  const group = kind === "pods" || kind === "services" ? "" : "apps";
  const allowed = (sub: string, verb: string) =>
    p.rules?.some(
      (r) =>
        r.resource === kind &&
        r.group === group &&
        r.subresource === sub &&
        r.verbs.includes(verb),
    ) === true;
  if (!allowed("", "list")) throw new ApiError(403, 403);
  signal.throwIfAborted();
  const { data } = await api<{ items: Workload[] }>(path, { ...opts, signal });
  if (!data.items.every((r) => r.metadata.namespace === namespace))
    throw new Error("Wrong namespace");
  return {
    items: data.items,
    scale:
      (kind === "deployments" || kind === "statefulsets") &&
      allowed("scale", "update"),
  };
}
export async function resize(
  scope: Scope,
  row: Workload,
  replicas: number,
  signal: AbortSignal,
) {
  const { path, opts } = locationFor(scope);
  const { name, resourceVersion, namespace } = row.metadata;
  if (
    !name ||
    !resourceVersion ||
    namespace !== scope.namespace ||
    !Number.isInteger(replicas) ||
    replicas < 0
  )
    throw new Error("Invalid scale");
  return api(path + "/" + encodeURIComponent(name) + "/scale", {
    ...opts,
    signal,
    method: "PUT",
    body: JSON.stringify({ replicas, resourceVersion }),
  });
}

export type Principal = {
  ID: string;
  DisplayName: string;
  Provider: string;
  Instance: string;
  Suspended: boolean;
  PlatformAdmin: boolean;
  Deleted: boolean;
  ObservedAt: string;
  ExpiresAt?: string;
};
export type Group = {
  ID: string;
  Name: string;
  Provider: string;
  Instance: string;
};
type Membership = { PrincipalID: string; GroupID: string };
type Slot = {
  ID: string;
  TargetID: string;
  Generation: string;
  Namespace: string;
  Role: string;
  Approved: boolean;
  RulesDigest: string;
  NamespaceUID: string;
  BindingName: string;
};
type Grant = {
  ID: string;
  PrincipalID: string;
  GroupID: string;
  EntryID: string;
  StartsAt: string;
  ExpiresAt?: string;
  RevokedAt?: string;
};
type State = {
  Target: {
    ID: string;
    Generation: string;
    Current: boolean;
    Revision: number;
  };
  Status: {
    ready: boolean;
    failure: string;
    observedAt?: string;
    credentialExpiresAt?: string;
  };
};
type Source = {
  Role: string;
  TargetID: string;
  Namespace: string;
  GroupID: string;
};
export type Review = {
  ID: string;
  Revision: number;
  ExpiresAt: string;
  Change: {
    Reason: string;
    Administrators?:
      | { PrincipalID: string; Action: "promote" | "demote" }[]
      | null;
    Suspend?: { PrincipalID: string; Suspend: boolean }[] | null;
  };
  Effects:
    | { PrincipalID: string; Before: Source[] | null; After: Source[] | null }[]
    | null;
  Targets: State["Target"][] | null;
};
type History = {
  actor: string;
  committedAt: string;
  revision: number;
  review: Review;
};
export type Inventory = {
  principals: Principal[];
  groups: Group[];
  memberships: Membership[];
  catalog: Slot[];
  grants: Grant[];
  targets: State[];
  pending: {
    id: string;
    name: string;
    displayName: string;
    apiServerUrl: string;
    generation: string;
    expiresAt: string;
    status: string;
  }[];
  history: History[];
  revision: number;
  installationId: string;
};
type Page<T> = {
  items: T[];
  total: number;
  revision: number;
  installationId: string;
};
export async function inventory(
  signal: AbortSignal,
  includePending = false,
): Promise<Inventory> {
  let version: number | undefined;
  let installationId = "";
  async function pages<T>(part: string) {
    const results: T[] = [];
    for (;;) {
      const suffix = results.length
        ? "?offset=" + results.length + "&revision=" + version
        : "";
      const { data } = await api<Page<T>>("/v1/admin/access/" + part + suffix, {
        signal,
      });
      version ??= data.revision;
      installationId ||= data.installationId;
      if (version !== data.revision || installationId !== data.installationId)
        throw new ApiError(
          409,
          409,
          "Inventory changed. Refresh and try again.",
        );
      results.push(...data.items);
      if (results.length === data.total) return results;
      if (!data.items.length || results.length > data.total)
        throw new Error("Invalid page");
    }
  }
  const [
    principals,
    groups,
    memberships,
    catalog,
    grants,
    targets,
    history,
    pending,
  ] = await Promise.all([
    pages<Principal>("principals"),
    pages<Group>("groups"),
    pages<Membership>("memberships"),
    pages<Slot>("catalog"),
    pages<Grant>("grants"),
    pages<State>("targets"),
    pages<History>("history"),
    includePending ? pages<Inventory["pending"][number]>("pending") : [],
  ]);
  return {
    principals,
    groups,
    memberships,
    catalog,
    grants,
    targets,
    history,
    pending,
    revision: version ?? 0,
    installationId,
  };
}
