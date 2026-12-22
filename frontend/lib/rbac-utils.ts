import {
  CLUSTER_SCOPED_KINDS,
  RESOURCE_DETAIL_PATHS,
} from "@/lib/constants.ts";

/** Build the detail page URL for a roleRef (Role or ClusterRole). */
export function resolveRoleHref(
  roleRefKind: string,
  roleRefName: string,
  namespace?: string,
): string {
  const kindKey = `${roleRefKind.toLowerCase()}s`; // ClusterRole → clusterroles
  const path = RESOURCE_DETAIL_PATHS[kindKey];
  if (!path) return "#";
  return CLUSTER_SCOPED_KINDS.has(kindKey)
    ? `${path}/${roleRefName}`
    : `${path}/${namespace}/${roleRefName}`;
}

/** A single effective permission rule with its source attribution. */
export interface EffectiveRule {
  apiGroups: string[];
  resources: string[];
  verbs: string[];
  source: string; // e.g. "Role: developer (via dev-binding in default)"
}

/** A binding with its resolved role rules (for the overview table). */
export interface ResolvedBinding {
  subjectKind: string;
  subjectName: string;
  subjectNamespace?: string;
  bindingKind: string;
  bindingName: string;
  bindingNamespace?: string;
  roleKind: string;
  roleName: string;
  /** undefined when the role could not be found */
  rulesCount?: number;
}

interface RoleRef {
  kind: string;
  name: string;
  apiGroup: string;
}

interface Subject {
  kind: string;
  name: string;
  namespace?: string;
}

interface PolicyRule {
  apiGroups?: string[];
  resources?: string[];
  nonResourceURLs?: string[];
  verbs?: string[];
}

export interface BindingLike {
  metadata: { name: string; namespace?: string };
  roleRef: RoleRef;
  subjects?: Subject[];
}

export interface RoleLike {
  metadata: { name: string; namespace?: string };
  rules?: PolicyRule[];
}

/** Build a consistent map key for a role lookup. Use everywhere to avoid key drift. */
export function roleMapKey(
  kind: string,
  namespace: string | undefined,
  name: string,
): string {
  return kind === "ClusterRole" ? `cluster:${name}` : `${namespace}:${name}`;
}

/**
 * Build a flat array of resolved bindings from raw RBAC resources.
 * Each entry links a subject to a binding to a role with a rules count.
 */
export function resolveBindings(
  bindings: BindingLike[],
  roles: Map<string, RoleLike>,
): ResolvedBinding[] {
  const result: ResolvedBinding[] = [];

  for (const b of bindings) {
    if (!b.subjects) continue;

    const roleKey = roleMapKey(
      b.roleRef.kind,
      b.metadata.namespace,
      b.roleRef.name,
    );
    const role = roles.get(roleKey);

    for (const s of b.subjects) {
      result.push({
        subjectKind: s.kind,
        subjectName: s.name,
        subjectNamespace: s.namespace,
        bindingKind: b.metadata.namespace
          ? "RoleBinding"
          : "ClusterRoleBinding",
        bindingName: b.metadata.name,
        bindingNamespace: b.metadata.namespace,
        roleKind: b.roleRef.kind,
        roleName: b.roleRef.name,
        rulesCount: role ? (role.rules?.length ?? 0) : undefined,
      });
    }
  }

  return result;
}

/**
 * One subject's identity. Names repeat: service accounts are namespaced, and a
 * user and a service account can share a name.
 */
export function subjectKey(kind: string, name: string, ns?: string): string {
  return `${kind}:${ns ?? ""}:${name}`;
}

/**
 * The rules bound directly to one subject, with their source. Rights it gets
 * through a group are not included, and rules are not merged.
 */
export function computeEffectivePermissions(
  subject: string,
  bindings: BindingLike[],
  roles: Map<string, RoleLike>,
): EffectiveRule[] {
  const result: EffectiveRule[] = [];

  for (const b of bindings) {
    if (
      !b.subjects?.some(
        (s) => subjectKey(s.kind, s.name, s.namespace) === subject,
      )
    ) {
      continue;
    }

    const roleKey = roleMapKey(
      b.roleRef.kind,
      b.metadata.namespace,
      b.roleRef.name,
    );
    const role = roles.get(roleKey);

    if (!role?.rules) {
      result.push({
        apiGroups: [],
        resources: [role ? "(role has no rules)" : "(role not found)"],
        verbs: ["—"],
        source: `${b.roleRef.kind}: ${b.roleRef.name} (via ${b.metadata.name}${
          b.metadata.namespace ? ` in ${b.metadata.namespace}` : ""
        })`,
      });
      continue;
    }

    for (const rule of role.rules) {
      result.push({
        apiGroups: rule.apiGroups ?? [""],
        resources: rule.resources ?? rule.nonResourceURLs ?? [],
        verbs: rule.verbs ?? [],
        source: `${b.roleRef.kind}: ${b.roleRef.name} (via ${b.metadata.name}${
          b.metadata.namespace ? ` in ${b.metadata.namespace}` : ""
        })`,
      });
    }
  }

  return result;
}
