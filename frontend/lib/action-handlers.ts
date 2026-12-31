/**
 * Resource action handlers — maps action IDs to API calls.
 * Used by ResourceTable's kebab menu.
 *
 * Isomorphism contract: this file is the parallel-edit target for
 * `mobile/lib/api/resource_actions.dart`. ActionId variants and the
 * `ACTIONS_BY_KIND` map must stay in sync across both files.
 *
 * Domain-specific writes intentionally OUTSIDE this map (PR-5e-review #20):
 *   - ESO Force Sync (`ESOExternalSecretDetail.tsx` → `esoApi.forceSync*`)
 *   - ESO Bulk Refresh (`ESOBulkRefreshDialog.tsx` → bulk-refresh routes)
 * These live on their own domain controllers (mobile equivalents:
 * `force_sync_controller.dart`, `bulk_refresh_controller.dart`) and
 * are launched from per-detail / per-dashboard buttons rather than the
 * generic kebab menu. The rationale is documented in the CLAUDE.md
 * mobile invariant covering domain-specific `AutoDisposeFamilyNotifier`
 * write controllers. Do NOT migrate them into the action map — the
 * scope-resolve + poll-loop shape doesn't fit the single-shot
 * `executeAction` contract.
 */
import { apiDelete, apiPost } from "@/lib/api.ts";
import { apiResourceForKind } from "@/lib/constants.ts";
import type { K8sResource, RBACSummary } from "@/lib/k8s-types.ts";
import { canPerform } from "@/lib/permissions.ts";

/** Valid action identifiers. */
export type ActionId = "scale" | "restart" | "delete" | "suspend" | "trigger";

/**
 * Actions available per resource kind, keyed by the web's adapter slug
 * (`pvcs`, not mobile's `persistentvolumeclaims`; see apiResourceForKind).
 *
 * Differences from the mobile map, on purpose: mobile has `rollback` on
 * deployments and defers rolebinding / clusterrolebinding delete.
 */
export const ACTIONS_BY_KIND: Record<string, ActionId[]> = {
  deployments: ["scale", "restart", "delete"],
  statefulsets: ["scale", "restart", "delete"],
  daemonsets: ["restart", "delete"],
  replicasets: ["delete"],
  pods: ["delete"],
  jobs: ["suspend", "delete"],
  cronjobs: ["suspend", "trigger", "delete"],
  services: ["delete"],
  ingresses: ["delete"],
  networkpolicies: ["delete"],
  configmaps: ["delete"],
  secrets: ["delete"],
  pvcs: ["delete"],
  namespaces: ["delete"],
  rolebindings: ["delete"],
  clusterrolebindings: ["delete"],
};

/** Maps action IDs to the k8s verb needed to perform them. */
const ACTION_VERB_MAP: Record<ActionId, string> = {
  scale: "update",
  restart: "update",
  delete: "delete",
  suspend: "update",
  trigger: "create", // trigger creates a Job
};

/** Filter actions to only those the user has k8s permission for. */
export function getVisibleActions(
  kind: string,
  namespace: string,
  rbac: RBACSummary | null,
): ActionId[] {
  const all = ACTIONS_BY_KIND[kind] ?? [];
  if (!rbac) return all; // Permissions not loaded — show all (optimistic)
  // The RBAC summary keys on API resource names, not adapter slugs.
  const resource = apiResourceForKind(kind);
  return all.filter((actionId) =>
    canPerform(rbac, resource, ACTION_VERB_MAP[actionId], namespace),
  );
}

/**
 * Action metadata for UI rendering.
 *
 * Mobile parity note: `mobile/lib/api/resource_actions.dart` ports this
 * shape but extends `ActionMeta` with a `typeToConfirm: String?` field
 * (the destructive resource name to type) and drops the `confirm`
 * discriminator (mobile uses `typeToConfirm != null` as the sole signal).
 * If the web `confirm` field is replaced or extended, mirror the change
 * in the Dart port so the two stay in lockstep.
 */
export interface ActionMeta {
  label: string;
  danger?: boolean;
  /** "confirm" = simple OK/Cancel, "destructive" = type name to confirm */
  confirm?: "confirm" | "destructive";
  confirmMessage?: string;
}

/**
 * Get display metadata for an action, considering the resource's current
 * state. `kind` is the caller's slug; list rows carry no `kind` field, so
 * without it a namespace delete could not be told apart.
 */
export function getActionMeta(
  actionId: ActionId,
  resource: K8sResource,
  kind?: string,
): ActionMeta {
  switch (actionId) {
    case "scale":
      return { label: "Scale" };
    case "restart":
      return {
        label: "Restart",
        confirm: "confirm",
        confirmMessage:
          "This will perform a rolling restart, cycling all pods.",
      };
    case "delete": {
      const owners = resource.metadata.ownerReferences;
      const owner = owners && owners.length > 0 ? owners[0] : null;
      const resourceKind = (resource as { kind?: string }).kind ?? "resource";
      const name = resource.metadata.name;
      // A namespace delete cascades to everything in it; the type-to-confirm
      // gate only means something if the message says so (as on mobile).
      const isNamespace = resourceKind === "Namespace" || kind === "namespaces";
      const msg = isNamespace
        ? `This will delete namespace "${name}" AND every resource inside it (pods, services, configmaps, secrets, etc.). This cannot be undone.`
        : owner
          ? `This ${resourceKind} is managed by ${owner.kind}/${owner.name} and will be recreated after deletion.`
          : `This will permanently delete "${name}".`;
      return {
        label: "Delete",
        danger: true,
        confirm: "destructive",
        confirmMessage: msg,
      };
    }
    case "suspend": {
      const spec = resource.spec as { suspend?: boolean } | undefined;
      const suspended = spec?.suspend === true;
      return {
        label: suspended ? "Resume" : "Suspend",
        confirm: "confirm",
        confirmMessage: suspended
          ? "Resume scheduling/execution?"
          : "Suspend scheduling/execution?",
      };
    }
    case "trigger":
      return {
        label: "Trigger Job",
        confirm: "confirm",
        confirmMessage: "Create a new Job from this CronJob's template?",
      };
    default:
      return { label: actionId };
  }
}

/**
 * The API path of one resource. A cluster-scoped resource (empty namespace)
 * has no namespace segment: `/resources/namespaces/<name>`, never
 * `/resources/namespaces//<name>`, which the backend reads as an empty name.
 * Mirrors `_resourceBase` in mobile/lib/api/resource_actions.dart.
 */
export function resourcePath(
  kind: string,
  namespace: string,
  name: string,
): string {
  const base = `/v1/resources/${encodeURIComponent(kind)}`;
  const item = encodeURIComponent(name);
  return namespace
    ? `${base}/${encodeURIComponent(namespace)}/${item}`
    : `${base}/${item}`;
}

/** Execute a resource action. Returns a result message on success, throws on error. */
export async function executeAction(
  actionId: ActionId,
  kind: string,
  namespace: string,
  name: string,
  params?: Record<string, unknown>,
): Promise<string> {
  const path = resourcePath(kind, namespace, name);

  switch (actionId) {
    case "scale": {
      const replicas = params?.replicas;
      if (typeof replicas !== "number" || replicas < 0) {
        throw new Error("replicas must be a non-negative number");
      }
      await apiPost(`${path}/scale`, { replicas });
      return `Scaled to ${replicas} replicas`;
    }
    case "restart":
      await apiPost(`${path}/restart`);
      return "Rolling restart initiated";
    case "delete":
      if (params?.uid !== undefined) {
        if (typeof params.uid !== "string" || !params.uid)
          throw new Error("Missing object UID. Refresh the list.");
        await apiDelete(`${path}?uid=${encodeURIComponent(params.uid)}`);
      } else {
        await apiDelete(path);
      }
      return `Deleted ${name}`;
    case "suspend": {
      const suspend = params?.suspend;
      if (typeof suspend !== "boolean") {
        throw new Error("suspend must be a boolean");
      }
      await apiPost(`${path}/suspend`, { suspend });
      return suspend ? "Suspended" : "Resumed";
    }
    case "trigger": {
      const res = await apiPost<{ metadata: { name: string } }>(
        `${path}/trigger`,
      );
      const jobName = res?.data?.metadata?.name ?? "unknown";
      return `Job "${jobName}" created`;
    }
    default:
      throw new Error(`Unknown action: ${actionId}`);
  }
}
