import {
  LOCAL_CLUSTER_ID,
  LOCAL_GENERATION,
  UNKNOWN_GENERATION,
} from "./cluster.ts";

export const localOperationsPin = {
  clusterId: LOCAL_CLUSTER_ID,
  generation: LOCAL_GENERATION,
};
export interface OperationsPin {
  clusterId: string;
  generation: string;
}
export interface OperationsScope {
  namespace?: string;
  resource?: string;
  name?: string;
  uid?: string;
  alert?: string;
}

const nativeKinds = new Map<string, [string, string]>([
  ["Pod", ["v1", "pods"]],
  ["ConfigMap", ["v1", "configmaps"]],
  ["PersistentVolumeClaim", ["v1", "persistentvolumeclaims"]],
  ["NetworkPolicy", ["networking.k8s.io/v1", "networkpolicies"]],
  ["EndpointSlice", ["discovery.k8s.io/v1", "endpointslices"]],
  ["Service", ["v1", "services"]],
  ["Deployment", ["apps/v1", "deployments"]],
  ["StatefulSet", ["apps/v1", "statefulsets"]],
  ["DaemonSet", ["apps/v1", "daemonsets"]],
  ["ReplicaSet", ["apps/v1", "replicasets"]],
  ["Job", ["batch/v1", "jobs"]],
  ["CronJob", ["batch/v1", "cronjobs"]],
]);
const validPart = (value?: string) =>
  typeof value === "string" && /^[a-zA-Z0-9._-]{1,253}$/.test(value);

export function topologyScope(
  kind: string,
  namespace: string,
  name: string,
): OperationsScope | null {
  const native = nativeKinds.get(kind);
  return native && validPart(namespace) && validPart(name)
    ? { namespace, name, resource: native[1] }
    : null;
}

interface EventReference {
  kind: string;
  name: string;
  namespace?: string;
  apiVersion?: string;
  uid?: string;
}
export function eventScope(ref?: EventReference): OperationsScope | null {
  if (
    !ref?.namespace ||
    !validPart(ref.uid) ||
    nativeKinds.get(ref.kind)?.[0] !== ref.apiVersion
  )
    return null;
  const scope = topologyScope(ref.kind, ref.namespace, ref.name);
  return scope && { ...scope, uid: ref.uid };
}

export function operationsHref(
  pin: OperationsPin,
  scope: OperationsScope | null,
) {
  if (
    !scope ||
    !pin.clusterId ||
    !pin.generation ||
    pin.generation === UNKNOWN_GENERATION
  )
    return null;
  if (
    scope.alert !== undefined &&
    (pin.clusterId !== LOCAL_CLUSTER_ID ||
      !scope.namespace ||
      !validPart(scope.alert))
  )
    return null;
  const query = new URLSearchParams({
    clusterId: pin.clusterId,
    generation: pin.generation,
  });
  for (const key of [
    "namespace",
    "resource",
    "name",
    "uid",
    "alert",
  ] as const) {
    const value = scope[key];
    if (value === undefined) continue;
    if (!validPart(value)) return null;
    query.set(key, value);
  }
  return `/ai/operations?${query}`;
}
