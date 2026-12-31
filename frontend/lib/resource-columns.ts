/**
 * Column definitions for each resource type used by ResourceTable.
 */
import { createElement, type ReactNode } from "react";
import { StatusDot } from "@/components/ui/StatusDot.tsx";
import { age } from "@/lib/format.ts";
import type {
  ClusterRole,
  ClusterRoleBinding,
  ConfigMap,
  CronJob,
  DaemonSet,
  Deployment,
  EndpointSlice,
  HorizontalPodAutoscaler,
  Ingress,
  Job,
  K8sEvent,
  K8sResource,
  Namespace,
  NetworkPolicy,
  Node,
  PersistentVolume,
  PersistentVolumeClaim,
  Pod,
  PodDisruptionBudget,
  ReplicaSet,
  Role,
  RoleBinding,
  Secret,
  Service,
  ServiceAccount,
  StatefulSet,
  StorageClass,
} from "@/lib/k8s-types.ts";
import { firstBy, statusIndex } from "@/src/lib/first-by.ts";

interface Column<T> {
  key: string;
  label: string;
  sortable?: boolean;
  render?: (item: T) => ReactNode;
  /** CSS track size; default is an equal share. */
  width?: string;
  align?: "left" | "right";
}

const nameCol: Column<K8sResource> = {
  key: "name",
  label: "Name",
  sortable: true,
  width: "minmax(0, 2.4fr)",
  render: (r) =>
    createElement(
      "span",
      {
        style: {
          color: "var(--accent)",
          fontFamily: "var(--font-mono, monospace)",
          fontWeight: 500,
          fontSize: "13px",
        },
      },
      r.metadata.name,
    ),
};

const namespaceCol: Column<K8sResource> = {
  key: "namespace",
  label: "Namespace",
  sortable: true,
  render: (r) => styledMono(r.metadata.namespace ?? "-"),
};

const ageCol: Column<K8sResource> = {
  key: "age",
  label: "Age",
  sortable: true,
  align: "right",
  width: "64px",
  render: (r) => styledAge(r.metadata.creationTimestamp),
};

function styledAge(timestamp: string): ReactNode {
  return styledMono(age(timestamp));
}

const BADGE_COLORS = {
  success: { dot: "var(--success)", text: "var(--text-secondary)" },
  neutral: { dot: "var(--text-muted)", text: "var(--text-secondary)" },
  warning: { bg: "var(--warning-dim)", text: "var(--warning)" },
  error: { bg: "var(--error-dim)", text: "var(--error)" },
};

/** Healthy states stay quiet; only a state that needs attention is filled. */
function styledBadge(
  text: string,
  status: keyof typeof BADGE_COLORS,
): ReactNode {
  const c = BADGE_COLORS[status];
  const filled = "bg" in c;
  return createElement(
    "span",
    {
      style: {
        display: "inline-flex",
        alignItems: "center",
        gap: "8px",
        padding: filled ? "4px 8px" : 0,
        borderRadius: "8px",
        fontSize: "12px",
        fontWeight: filled ? 500 : 400,
        background: filled ? c.bg : undefined,
        color: c.text,
      },
    },
    filled ? null : createElement(StatusDot, { status, size: 6 }),
    text,
  );
}

export interface WorkloadState {
  /** Filter chip this state belongs to; "idle" belongs to none. */
  key: "running" | "progressing" | "failed" | "idle";
  label: string;
  tone: keyof typeof BADGE_COLORS;
}

/** One reading of a workload's replica counts, for the badge and the filter. */
export function workloadState(kind: string, r: K8sResource): WorkloadState {
  let up: number;
  let want: number;
  if (kind === "daemonsets") {
    const { status } = r as DaemonSet;
    up = status?.numberReady ?? 0;
    want = status?.desiredNumberScheduled ?? 0;
  } else {
    const { spec, status } = r as Deployment;
    up =
      (kind === "deployments"
        ? status?.availableReplicas
        : status?.readyReplicas) ?? 0;
    want = spec?.replicas ?? 0;
  }
  if (want === 0) {
    const label = kind === "daemonsets" ? "No nodes" : "Scaled to 0";
    return { key: "idle", label, tone: "neutral" };
  }
  if (up === 0) return { key: "failed", label: "Failed", tone: "error" };
  if (up < want) {
    return { key: "progressing", label: "Progressing", tone: "warning" };
  }
  return { key: "running", label: "Running", tone: "success" };
}

function workloadStatusCol(kind: string): Column<K8sResource> {
  return {
    key: "status",
    label: "Status",
    render: (r) => {
      const { label, tone } = workloadState(kind, r);
      return styledBadge(label, tone);
    },
  };
}

function styledReplicaDots(
  ready: number,
  desired: number,
  available?: number,
): ReactNode {
  const dots = [];
  for (let i = 0; i < desired; i++) {
    const isReady = i < ready;
    dots.push(
      createElement("div", {
        key: i,
        style: {
          width: "8px",
          height: "8px",
          borderRadius: "2px",
          background: isReady
            ? "var(--success)"
            : available !== undefined && i < available
              ? "var(--warning)"
              : "var(--error)",
        },
      }),
    );
  }
  return createElement(
    "div",
    { style: { display: "flex", alignItems: "center", gap: "6px" } },
    createElement("div", { style: { display: "flex", gap: "3px" } }, dots),
    createElement(
      "span",
      {
        style: {
          fontSize: "12px",
          fontFamily: "var(--font-mono, monospace)",
          color: "var(--text-secondary)",
        },
      },
      `${ready}/${desired}`,
    ),
  );
}

interface PodSelector {
  matchLabels?: Record<string, string>;
  matchExpressions?: { key: string; operator: string; values?: string[] }[];
}

/**
 * The pods a policy selects. The shared "app.kubernetes.io/" prefix is left out
 * so the part that tells rows apart fits; the full selector is in the title.
 */
function selectorCell(selector?: PodSelector): ReactNode {
  const pairs = [
    ...Object.entries(selector?.matchLabels ?? {}).map(([k, v]) => `${k}=${v}`),
    ...(selector?.matchExpressions ?? []).map((e) =>
      [e.key, e.operator, e.values?.join("|")].filter(Boolean).join(" "),
    ),
  ];
  if (pairs.length === 0) return styledMono("All pods");
  return createElement(
    "div",
    { title: pairs.join(", "), className: "line-clamp-2" },
    styledMono(
      pairs.map((p) => p.replace(/^app\.kubernetes\.io\//, "")).join(", "),
    ),
  );
}

/** Registry paths truncate to the part every image shares, so show the end. */
function styledImage(image: string): ReactNode {
  const short = image.split("@")[0].split("/").pop() ?? image;
  return createElement(
    "div",
    { title: image, className: "truncate" },
    styledMono(short),
  );
}

function styledMono(text: string): ReactNode {
  return createElement(
    "span",
    {
      style: {
        fontFamily: "var(--font-mono, monospace)",
        fontSize: "12px",
        color: "var(--text-secondary)",
      },
    },
    text,
  );
}

function styledNumber(value: number | string): ReactNode {
  return styledMono(String(value));
}

// ---- Per-resource column sets ----

const podColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "status",
    label: "Status",
    sortable: true,
    render: (r) => {
      const phase = (r as Pod).status?.phase ?? "Unknown";
      if (phase === "Running" || phase === "Succeeded") {
        return styledBadge(phase, "success");
      }
      if (phase === "Pending") return styledBadge(phase, "warning");
      return styledBadge(phase, "error");
    },
  },
  {
    key: "ready",
    label: "Ready",
    render: (r) => {
      const p = r as Pod;
      const containers = p.status?.containerStatuses ?? [];
      const readyCount = containers.filter((c) => c.ready).length;
      const total = containers.length || p.spec?.containers?.length || 0;
      return styledReplicaDots(readyCount, total);
    },
  },
  {
    key: "restarts",
    label: "Restarts",
    align: "right",
    sortable: true,
    render: (r) => {
      const containers = (r as Pod).status?.containerStatuses ?? [];
      const count = containers.reduce((sum, c) => sum + c.restartCount, 0);
      return styledMono(String(count));
    },
  },
  {
    key: "node",
    label: "Node",
    render: (r) => styledMono((r as Pod).spec?.nodeName ?? "-"),
  },
  ageCol,
];

const deploymentColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  workloadStatusCol("deployments"),
  {
    key: "replicas",
    label: "Replicas",
    sortable: false,
    render: (r) => {
      const dep = r as Deployment;
      return styledReplicaDots(
        dep.status?.readyReplicas ?? 0,
        dep.spec?.replicas ?? 0,
        dep.status?.availableReplicas ?? 0,
      );
    },
  },
  {
    key: "image",
    label: "Image",
    width: "minmax(0, 1.6fr)",
    sortable: false,
    render: (r) => {
      const dep = r as Deployment;
      return styledImage(
        dep.spec?.template?.spec?.containers?.[0]?.image ?? "-",
      );
    },
  },
  ageCol,
];

const statefulsetColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  workloadStatusCol("statefulsets"),
  {
    key: "replicas",
    label: "Replicas",
    render: (r) => {
      const s = r as StatefulSet;
      return styledReplicaDots(
        s.status?.readyReplicas ?? 0,
        s.spec?.replicas ?? 0,
      );
    },
  },
  {
    key: "image",
    label: "Image",
    width: "minmax(0, 1.6fr)",
    render: (r) => {
      const s = r as StatefulSet;
      return styledImage(s.spec?.template?.spec?.containers?.[0]?.image ?? "-");
    },
  },
  ageCol,
];

const daemonsetColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  workloadStatusCol("daemonsets"),
  {
    key: "replicas",
    label: "Nodes ready",
    render: (r) => {
      const ds = r as DaemonSet;
      return styledReplicaDots(
        ds.status?.numberReady ?? 0,
        ds.status?.desiredNumberScheduled ?? 0,
        ds.status?.numberAvailable ?? 0,
      );
    },
  },
  {
    key: "image",
    label: "Image",
    width: "minmax(0, 1.6fr)",
    render: (r) => {
      const ds = r as DaemonSet;
      return styledImage(
        ds.spec?.template?.spec?.containers?.[0]?.image ?? "-",
      );
    },
  },
  ageCol,
];

const serviceColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "type",
    label: "Type",
    sortable: true,
    render: (r) => styledMono((r as Service).spec?.type ?? "ClusterIP"),
  },
  {
    key: "clusterIP",
    label: "Cluster IP",
    render: (r) => styledMono((r as Service).spec?.clusterIP ?? "-"),
  },
  {
    key: "ports",
    label: "Ports",
    render: (r) => {
      const ports = (r as Service).spec?.ports;
      if (!ports?.length) return styledMono("-");
      return styledMono(
        ports.map((p) => `${p.port}/${p.protocol ?? "TCP"}`).join(", "),
      );
    },
  },
  ageCol,
];

const ingressColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "hosts",
    label: "Hosts",
    render: (r) => {
      const rules = (r as Ingress).spec?.rules;
      if (!rules?.length) return styledMono("-");
      return styledMono(rules.map((rule) => rule.host ?? "*").join(", "));
    },
  },
  {
    key: "address",
    label: "Address",
    render: (r) => {
      const lb = (r as Ingress).status?.loadBalancer?.ingress;
      if (!lb?.length) return styledMono("-");
      return styledMono(lb.map((i) => i.ip ?? i.hostname ?? "").join(", "));
    },
  },
  ageCol,
];

const configmapColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "keys",
    label: "Keys",
    align: "right",
    render: (r) => {
      const data = (r as ConfigMap).data;
      return styledMono(String(data ? Object.keys(data).length : 0));
    },
  },
  ageCol,
];

const secretColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "type",
    label: "Type",
    sortable: true,
    render: (r) => styledMono((r as Secret).type ?? "Opaque"),
  },
  {
    key: "keys",
    label: "Keys",
    align: "right",
    render: (r) => {
      const data = (r as Secret).data;
      return styledMono(String(data ? Object.keys(data).length : 0));
    },
  },
  ageCol,
];

const namespaceColumns: Column<K8sResource>[] = [
  nameCol,
  {
    key: "status",
    label: "Status",
    sortable: true,
    render: (r) => {
      const phase = (r as Namespace).status?.phase ?? "Active";
      return styledBadge(phase, phase === "Active" ? "success" : "warning");
    },
  },
  ageCol,
];

const nodeColumns: Column<K8sResource>[] = [
  nameCol,
  {
    key: "status",
    label: "Status",
    render: (r) => {
      const n = r as Node;
      const ready = n.status?.conditions?.find((c) => c.type === "Ready");
      return ready?.status === "True"
        ? styledBadge("Ready", "success")
        : styledBadge("Not ready", "error");
    },
  },
  {
    key: "roles",
    label: "Roles",
    render: (r) => {
      const labels = r.metadata.labels ?? {};
      const roles = Object.keys(labels)
        .filter((k) => k.startsWith("node-role.kubernetes.io/"))
        .map((k) => k.replace("node-role.kubernetes.io/", ""));
      return styledMono(roles.length ? roles.join(", ") : "-");
    },
  },
  {
    key: "version",
    label: "Version",
    render: (r) =>
      styledMono((r as Node).status?.nodeInfo?.kubeletVersion ?? "-"),
  },
  ageCol,
];

const pvcColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "status",
    label: "Status",
    sortable: true,
    render: (r) => {
      const phase = (r as PersistentVolumeClaim).status?.phase ?? "Pending";
      if (phase === "Bound") return styledBadge(phase, "success");
      if (phase === "Pending") return styledBadge(phase, "warning");
      return styledBadge(phase, "error");
    },
  },
  {
    key: "capacity",
    label: "Capacity",
    render: (r) => {
      const cap = (r as PersistentVolumeClaim).status?.capacity;
      return styledMono(cap?.storage ?? "-");
    },
  },
  {
    key: "storageClass",
    label: "Storage class",
    render: (r) =>
      styledMono((r as PersistentVolumeClaim).spec?.storageClassName ?? "-"),
  },
  ageCol,
];

const jobColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "status",
    label: "Status",
    render: (r) => {
      const j = r as Job;
      if (j.status?.completionTime) return styledBadge("Complete", "success");
      if ((j.status?.failed ?? 0) > 0) return styledBadge("Failed", "error");
      if ((j.status?.active ?? 0) > 0) return styledBadge("Running", "success");
      return styledBadge("Pending", "warning");
    },
  },
  {
    key: "completions",
    label: "Completions",
    render: (r) => {
      const j = r as Job;
      return styledReplicaDots(
        j.status?.succeeded ?? 0,
        j.spec?.completions ?? 1,
      );
    },
  },
  ageCol,
];

const cronjobColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "schedule",
    label: "Schedule",
    render: (r) => styledMono((r as CronJob).spec?.schedule ?? "-"),
  },
  {
    key: "suspend",
    label: "Suspend",
    render: (r) => {
      const suspended = (r as CronJob).spec?.suspend;
      return suspended
        ? styledBadge("Suspended", "warning")
        : styledBadge("Active", "success");
    },
  },
  {
    key: "lastSchedule",
    label: "Last schedule",
    render: (r) => {
      const t = (r as CronJob).status?.lastScheduleTime;
      return t ? styledAge(t) : styledMono("-");
    },
  },
  ageCol,
];

const networkpolicyColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "podSelector",
    label: "Applies to",
    width: "minmax(0, 2fr)",
    render: (r) => {
      return selectorCell((r as NetworkPolicy).spec?.podSelector);
    },
  },
  {
    key: "policyTypes",
    label: "Policy types",
    width: "112px",
    render: (r) => {
      const types = (r as NetworkPolicy).spec?.policyTypes ?? ["Ingress"];
      return styledMono(types.join(", "));
    },
  },
  {
    key: "rules",
    label: "Rules",
    align: "right",
    render: (r) => {
      const spec = (r as NetworkPolicy).spec;
      const ing = spec?.ingress?.length ?? 0;
      const egr = spec?.egress?.length ?? 0;
      const total = ing + egr;
      return styledMono(String(total));
    },
  },
  ageCol,
];

const roleColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "rules",
    label: "Rules",
    align: "right",
    render: (r) => styledNumber((r as Role).rules?.length ?? 0),
  },
  ageCol,
];

const clusterroleColumns: Column<K8sResource>[] = [
  nameCol,
  {
    key: "rules",
    label: "Rules",
    align: "right",
    render: (r) => styledNumber((r as ClusterRole).rules?.length ?? 0),
  },
  ageCol,
];

const rolebindingColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "roleRef",
    label: "Role",
    width: "minmax(0, 2fr)",
    render: (r) => {
      const rb = r as RoleBinding;
      return styledMono(`${rb.roleRef.kind}/${rb.roleRef.name}`);
    },
  },
  {
    key: "subjects",
    label: "Subjects",
    align: "right",
    render: (r) => styledNumber((r as RoleBinding).subjects?.length ?? 0),
  },
  ageCol,
];

const clusterrolebindingColumns: Column<K8sResource>[] = [
  nameCol,
  {
    key: "roleRef",
    label: "Role",
    width: "minmax(0, 2fr)",
    render: (r) => {
      const crb = r as ClusterRoleBinding;
      return styledMono(`${crb.roleRef.kind}/${crb.roleRef.name}`);
    },
  },
  {
    key: "subjects",
    label: "Subjects",
    align: "right",
    render: (r) =>
      styledNumber((r as ClusterRoleBinding).subjects?.length ?? 0),
  },
  ageCol,
];

const eventColumns: Column<K8sResource>[] = [
  {
    key: "type",
    label: "Type",
    sortable: true,
    width: "88px",
    render: (r) => {
      const type = (r as K8sEvent).type ?? "Normal";
      return type === "Normal"
        ? styledBadge(type, "neutral")
        : styledBadge(type, "warning");
    },
  },
  {
    key: "reason",
    label: "Reason",
    width: "minmax(0, 1.4fr)",
    sortable: true,
    render: (r) => (r as K8sEvent).reason ?? "-",
  },
  {
    key: "object",
    label: "Object",
    width: "minmax(0, 2fr)",
    render: (r) => {
      const obj = (r as K8sEvent).involvedObject;
      if (!obj) return "-";
      return styledMono(`${obj.kind}/${obj.name}`);
    },
  },
  {
    key: "message",
    label: "Message",
    render: (r) => (r as K8sEvent).message ?? "-",
    width: "minmax(0, 3fr)",
  },
  {
    key: "count",
    label: "Count",
    width: "56px",
    align: "right",
    render: (r) => styledNumber((r as K8sEvent).count ?? 1),
  },
  {
    key: "lastSeen",
    label: "Last seen",
    sortable: true,
    render: (r) => {
      const t = (r as K8sEvent).lastTimestamp;
      return t ? styledAge(t) : styledMono("-");
    },
  },
];

const validatingWebhookColumns: Column<K8sResource>[] = [
  nameCol,
  {
    key: "webhooks",
    label: "Webhooks",
    align: "right",
    render: (r) => {
      const webhooks = (r as K8sResource & { webhooks?: unknown[] }).webhooks;
      return styledNumber(webhooks?.length ?? 0);
    },
  },
  ageCol,
];

const mutatingWebhookColumns: Column<K8sResource>[] = [
  nameCol,
  {
    key: "webhooks",
    label: "Webhooks",
    align: "right",
    render: (r) => {
      const webhooks = (r as K8sResource & { webhooks?: unknown[] }).webhooks;
      return styledNumber(webhooks?.length ?? 0);
    },
  },
  ageCol,
];

const replicasetColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  workloadStatusCol("replicasets"),
  {
    key: "replicas",
    label: "Replicas",
    render: (r) => {
      const rs = r as ReplicaSet;
      return styledReplicaDots(
        rs.status?.readyReplicas ?? 0,
        rs.spec?.replicas ?? 0,
      );
    },
  },
  ageCol,
];

const hpaColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "targets",
    label: "Targets",
    render: (r) => {
      const hpa = r as HorizontalPodAutoscaler;
      const metrics = hpa.spec?.metrics;
      if (!metrics?.length) return "-";
      const statuses = hpa.status?.currentMetrics;
      // External and value-only targets display their type without a lookup.
      let byResource:
        | ReadonlyMap<string | undefined, NonNullable<typeof statuses>[number]>
        | undefined;
      return metrics
        .map((m) => {
          if (m.resource?.target?.averageUtilization) {
            byResource ??= statusIndex(statuses, metrics.length, (rows) =>
              firstBy(rows, (cm) => cm.resource?.name),
            );
            const current = byResource
              ? byResource.get(m.resource.name)
              : statuses?.find((cm) => cm.resource?.name === m.resource?.name);
            const currentVal = current?.resource?.current?.averageUtilization;
            return `${
              currentVal ?? "<unknown>"
            }%/${m.resource.target.averageUtilization}%`;
          }
          return m.type;
        })
        .join(", ");
    },
  },
  {
    key: "minReplicas",
    label: "Min",
    align: "right",
    render: (r) =>
      styledNumber((r as HorizontalPodAutoscaler).spec?.minReplicas ?? 1),
  },
  {
    key: "maxReplicas",
    label: "Max",
    align: "right",
    render: (r) =>
      styledNumber((r as HorizontalPodAutoscaler).spec?.maxReplicas ?? 0),
  },
  {
    key: "currentReplicas",
    label: "Replicas",
    align: "right",
    render: (r) =>
      styledNumber((r as HorizontalPodAutoscaler).status?.currentReplicas ?? 0),
  },
  ageCol,
];

const pvColumns: Column<K8sResource>[] = [
  nameCol,
  {
    key: "capacity",
    label: "Capacity",
    width: "72px",
    render: (r) =>
      styledMono((r as PersistentVolume).spec?.capacity?.storage ?? "-"),
  },
  {
    key: "accessModes",
    label: "Access modes",
    width: "104px",
    render: (r) =>
      styledMono((r as PersistentVolume).spec?.accessModes?.join(", ") ?? "-"),
  },
  {
    key: "reclaimPolicy",
    label: "Reclaim policy",
    width: "88px",
    render: (r) =>
      styledMono(
        (r as PersistentVolume).spec?.persistentVolumeReclaimPolicy ?? "-",
      ),
  },
  {
    key: "status",
    label: "Status",
    sortable: true,
    render: (r) => {
      const phase = (r as PersistentVolume).status?.phase ?? "Available";
      if (phase === "Available" || phase === "Bound") {
        return styledBadge(phase, "success");
      }
      if (phase === "Released") return styledBadge(phase, "warning");
      return styledBadge(phase, "error");
    },
  },
  {
    key: "storageClass",
    label: "Storage class",
    width: "104px",
    render: (r) =>
      styledMono((r as PersistentVolume).spec?.storageClassName ?? "-"),
  },
  {
    key: "claim",
    label: "Claim",
    width: "minmax(0, 2fr)",
    render: (r) => {
      const ref = (r as PersistentVolume).spec?.claimRef;
      if (!ref) return styledMono("-");
      const text = `${ref.namespace}/${ref.name}`;
      return createElement(
        "div",
        { title: text, className: "line-clamp-2" },
        styledMono(text),
      );
    },
  },
  ageCol,
];

const storageclassColumns: Column<K8sResource>[] = [
  nameCol,
  {
    key: "provisioner",
    label: "Provisioner",
    render: (r) => styledMono((r as StorageClass).provisioner ?? "-"),
  },
  {
    key: "reclaimPolicy",
    label: "Reclaim policy",
    render: (r) => styledMono((r as StorageClass).reclaimPolicy ?? "-"),
  },
  {
    key: "volumeBindingMode",
    label: "Volume binding mode",
    render: (r) => styledMono((r as StorageClass).volumeBindingMode ?? "-"),
  },
  ageCol,
];

const resourcequotaColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  ageCol,
];

const limitrangeColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  ageCol,
];

const serviceaccountColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "secrets",
    label: "Secrets",
    align: "right",
    render: (r) =>
      styledMono(String((r as ServiceAccount).secrets?.length ?? 0)),
  },
  ageCol,
];

const pdbColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "minAvailable",
    label: "Min available",
    align: "right",
    render: (r) => {
      const v = (r as PodDisruptionBudget).spec?.minAvailable;
      return styledNumber(v ?? "-");
    },
  },
  {
    key: "maxUnavailable",
    label: "Max unavailable",
    align: "right",
    render: (r) => {
      const v = (r as PodDisruptionBudget).spec?.maxUnavailable;
      return styledNumber(v ?? "-");
    },
  },
  {
    key: "currentHealthy",
    label: "Current healthy",
    align: "right",
    render: (r) =>
      styledNumber((r as PodDisruptionBudget).status?.currentHealthy ?? 0),
  },
  {
    key: "desiredHealthy",
    label: "Desired healthy",
    align: "right",
    render: (r) =>
      styledNumber((r as PodDisruptionBudget).status?.desiredHealthy ?? 0),
  },
  ageCol,
];

const endpointsliceColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "addressType",
    label: "Address type",
    render: (r) => styledMono((r as EndpointSlice).addressType ?? "-"),
  },
  {
    key: "ports",
    label: "Ports",
    render: (r) => {
      const ports = (r as EndpointSlice).ports;
      if (!ports?.length) return styledMono("-");
      return styledMono(
        ports.map((p) => `${p.port ?? ""}/${p.protocol ?? "TCP"}`).join(", "),
      );
    },
  },
  {
    key: "endpoints",
    label: "Endpoints",
    render: (r) => {
      const eps = (r as EndpointSlice).endpoints ?? [];
      const ready = eps.filter((e) => e.conditions?.ready !== false).length;
      return ready < eps.length
        ? styledBadge(`${ready}/${eps.length} ready`, "warning")
        : styledMono(String(eps.length));
    },
  },
  ageCol,
];

const ciliumnetworkpolicyColumns: Column<K8sResource>[] = [
  nameCol,
  namespaceCol,
  {
    key: "endpointSelector",
    label: "Applies to",
    width: "minmax(0, 2fr)",
    render: (r) =>
      selectorCell(
        (r as K8sResource & { spec?: { endpointSelector?: PodSelector } }).spec
          ?.endpointSelector,
      ),
  },
  {
    key: "rules",
    label: "Rules",
    align: "right",
    render: (r) => {
      const spec = (
        r as K8sResource & {
          spec?: {
            ingress?: unknown[];
            ingressDeny?: unknown[];
            egress?: unknown[];
            egressDeny?: unknown[];
          };
        }
      ).spec;
      const count =
        (spec?.ingress?.length ?? 0) +
        (spec?.ingressDeny?.length ?? 0) +
        (spec?.egress?.length ?? 0) +
        (spec?.egressDeny?.length ?? 0);
      return styledNumber(count);
    },
  },
  ageCol,
];

// ---------------------------------------------------------------------------
// Versioned kinds: read at whichever API version the cluster serves, so the
// shape is not one TypeScript type. Fields are read by path and shown as text.
// ---------------------------------------------------------------------------

/** Reads a dotted path from an object the table has no type for. */
function field(r: K8sResource, path: string): unknown {
  let v: unknown = r;
  for (const k of path.split(".")) {
    v = (v as Record<string, unknown> | undefined)?.[k];
  }
  return v;
}

function textColumn(path: string, label: string): Column<K8sResource> {
  return {
    key: path,
    label,
    render: (r) => {
      const v = field(r, path);
      return styledMono(
        Array.isArray(v) ? v.join(", ") || "-" : String(v ?? "-"),
      );
    },
  };
}

function countColumn(path: string, label: string): Column<K8sResource> {
  return {
    key: path,
    label,
    align: "right",
    render: (r) => {
      const v = field(r, path);
      return styledMono(String(Array.isArray(v) ? v.length : 0));
    },
  };
}

function versionedColumns(
  namespaced: boolean,
  ...extra: Column<K8sResource>[]
): Column<K8sResource>[] {
  return [nameCol, ...(namespaced ? [namespaceCol] : []), ...extra, ageCol];
}

const versionedKindColumns: Record<string, Column<K8sResource>[]> = {
  validatingadmissionpolicies: versionedColumns(
    false,
    textColumn("spec.failurePolicy", "Failure policy"),
    countColumn("spec.validations", "Validations"),
  ),
  validatingadmissionpolicybindings: versionedColumns(
    false,
    textColumn("spec.policyName", "Policy"),
    textColumn("spec.validationActions", "Actions"),
  ),
  mutatingadmissionpolicies: versionedColumns(
    false,
    textColumn("spec.failurePolicy", "Failure policy"),
    countColumn("spec.mutations", "Mutations"),
  ),
  mutatingadmissionpolicybindings: versionedColumns(
    false,
    textColumn("spec.policyName", "Policy"),
  ),
  volumeattributesclasses: versionedColumns(
    false,
    textColumn("driverName", "Driver"),
  ),
  clustertrustbundles: versionedColumns(
    false,
    textColumn("spec.signerName", "Signer"),
  ),
  podcertificaterequests: versionedColumns(
    true,
    textColumn("spec.signerName", "Signer"),
    textColumn("spec.podName", "Pod"),
  ),
  storageversionmigrations: versionedColumns(
    false,
    textColumn("spec.resource.group", "Group"),
    textColumn("spec.resource.resource", "Resource"),
  ),
  deviceclasses: versionedColumns(
    false,
    countColumn("spec.selectors", "Selectors"),
  ),
  resourceslices: versionedColumns(
    false,
    textColumn("spec.driver", "Driver"),
    textColumn("spec.nodeName", "Node"),
    countColumn("spec.devices", "Devices"),
  ),
  devicetaintrules: versionedColumns(
    false,
    textColumn("spec.taint.key", "Taint key"),
    textColumn("spec.taint.effect", "Effect"),
  ),
  resourceclaims: versionedColumns(
    true,
    {
      key: "allocated",
      label: "State",
      render: (r) =>
        field(r, "status.allocation")
          ? styledBadge("Allocated", "success")
          : styledBadge("Pending", "warning"),
    },
    countColumn("status.reservedFor", "Reserved for"),
  ),
  resourceclaimtemplates: versionedColumns(true),
};

/** Maps API kind string to its column config. */
export const RESOURCE_COLUMNS: Record<string, Column<K8sResource>[]> = {
  pods: podColumns,
  deployments: deploymentColumns,
  statefulsets: statefulsetColumns,
  daemonsets: daemonsetColumns,
  services: serviceColumns,
  ingresses: ingressColumns,
  configmaps: configmapColumns,
  secrets: secretColumns,
  namespaces: namespaceColumns,
  nodes: nodeColumns,
  pvcs: pvcColumns,
  jobs: jobColumns,
  cronjobs: cronjobColumns,
  networkpolicies: networkpolicyColumns,
  roles: roleColumns,
  clusterroles: clusterroleColumns,
  rolebindings: rolebindingColumns,
  clusterrolebindings: clusterrolebindingColumns,
  replicasets: replicasetColumns,
  hpas: hpaColumns,
  pvs: pvColumns,
  storageclasses: storageclassColumns,
  resourcequotas: resourcequotaColumns,
  limitranges: limitrangeColumns,
  serviceaccounts: serviceaccountColumns,
  pdbs: pdbColumns,
  endpointslices: endpointsliceColumns,
  events: eventColumns,
  validatingwebhookconfigurations: validatingWebhookColumns,
  mutatingwebhookconfigurations: mutatingWebhookColumns,
  ciliumnetworkpolicies: ciliumnetworkpolicyColumns,
  ...versionedKindColumns,
};
