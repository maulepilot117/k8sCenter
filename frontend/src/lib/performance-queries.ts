import type { ValueUnit } from "@/components/charts/chart-theme.ts";

/** Slug-based metric definitions per resource kind.
 * Each slug maps to a server-owned PromQL template in the backend Registry
 * (backend/internal/monitoring/query_registry.go).
 * The backend enforces RBAC per slug — no raw PromQL is sent from the client.
 * Finding P2-4 of the 2026-05-22 security audit.
 */
const MIB = 1024 * 1024;
const GIB = 1024 * MIB;

interface QueryDef {
  title: string;
  slug: string;
  unit: ValueUnit;
  /** Multiplier from the value the backend reports (MB, GiB) to the unit's base (bytes). */
  scale?: number;
}

export const QUERIES: Record<string, QueryDef[]> = {
  deployments: [
    { title: "CPU Usage (cores)", slug: "deployments/cpu", unit: "cores" },
    {
      title: "Memory Usage (MB)",
      slug: "deployments/memory",
      unit: "bytes",
      scale: MIB,
    },
    {
      title: "Network Rx (KB/s)",
      slug: "deployments/network-rx",
      unit: "number",
    },
    {
      title: "Network Tx (KB/s)",
      slug: "deployments/network-tx",
      unit: "number",
    },
    { title: "Replicas", slug: "deployments/replicas", unit: "number" },
    {
      title: "Unavailable Replicas",
      slug: "deployments/replicas-unavailable",
      unit: "number",
    },
    {
      title: "CPU Request (cores)",
      slug: "deployments/cpu-request",
      unit: "cores",
    },
    {
      title: "Memory Request (MB)",
      slug: "deployments/memory-request",
      unit: "bytes",
      scale: MIB,
    },
  ],
  pods: [
    { title: "CPU Usage (cores)", slug: "pods/cpu", unit: "cores" },
    {
      title: "Memory Usage (MB)",
      slug: "pods/memory",
      unit: "bytes",
      scale: MIB,
    },
    { title: "Network Rx (KB/s)", slug: "pods/network-rx", unit: "number" },
    { title: "Network Tx (KB/s)", slug: "pods/network-tx", unit: "number" },
    { title: "Container Restarts", slug: "pods/restarts", unit: "number" },
    { title: "Cilium Policy Drops", slug: "pods/cilium-drops", unit: "number" },
  ],
  nodes: [
    { title: "CPU Usage %", slug: "nodes/cpu", unit: "percent" },
    { title: "Memory Usage %", slug: "nodes/memory", unit: "percent" },
    { title: "Load Average (5m)", slug: "nodes/load", unit: "number" },
    { title: "Network Rx (MB/s)", slug: "nodes/network-rx", unit: "number" },
    { title: "Network Tx (MB/s)", slug: "nodes/network-tx", unit: "number" },
    { title: "Disk Read (MB/s)", slug: "nodes/disk-read", unit: "number" },
    { title: "Disk Write (MB/s)", slug: "nodes/disk-write", unit: "number" },
  ],
  statefulsets: [
    { title: "CPU Usage (cores)", slug: "statefulsets/cpu", unit: "cores" },
    {
      title: "Memory Usage (MB)",
      slug: "statefulsets/memory",
      unit: "bytes",
      scale: MIB,
    },
    {
      title: "Network Rx (KB/s)",
      slug: "statefulsets/network-rx",
      unit: "number",
    },
    {
      title: "Network Tx (KB/s)",
      slug: "statefulsets/network-tx",
      unit: "number",
    },
    {
      title: "Ready Replicas",
      slug: "statefulsets/replicas-ready",
      unit: "number",
    },
    {
      title: "CPU Request (cores)",
      slug: "statefulsets/cpu-request",
      unit: "cores",
    },
    {
      title: "Memory Request (MB)",
      slug: "statefulsets/memory-request",
      unit: "bytes",
      scale: MIB,
    },
  ],
  daemonsets: [
    { title: "CPU Usage (cores)", slug: "daemonsets/cpu", unit: "cores" },
    {
      title: "Memory Usage (MB)",
      slug: "daemonsets/memory",
      unit: "bytes",
      scale: MIB,
    },
    {
      title: "Network Rx (KB/s)",
      slug: "daemonsets/network-rx",
      unit: "number",
    },
    { title: "Ready / Desired", slug: "daemonsets/ready", unit: "number" },
    {
      title: "CPU Request (cores)",
      slug: "daemonsets/cpu-request",
      unit: "cores",
    },
    {
      title: "Memory Request (MB)",
      slug: "daemonsets/memory-request",
      unit: "bytes",
      scale: MIB,
    },
  ],
  replicasets: [
    { title: "CPU Usage (cores)", slug: "replicasets/cpu", unit: "cores" },
    {
      title: "Memory Usage (MB)",
      slug: "replicasets/memory",
      unit: "bytes",
      scale: MIB,
    },
  ],
  jobs: [
    { title: "CPU Usage (cores)", slug: "jobs/cpu", unit: "cores" },
    {
      title: "Memory Usage (MB)",
      slug: "jobs/memory",
      unit: "bytes",
      scale: MIB,
    },
  ],
  cronjobs: [
    { title: "Last Job CPU (cores)", slug: "cronjobs/cpu", unit: "cores" },
    {
      title: "Last Job Memory (MB)",
      slug: "cronjobs/memory",
      unit: "bytes",
      scale: MIB,
    },
  ],
  services: [
    {
      title: "Endpoint Pods CPU (cores)",
      slug: "services/endpoint-cpu",
      unit: "cores",
    },
  ],
  storageclasses: [
    { title: "PV Count", slug: "storageclasses/pv-count", unit: "number" },
    { title: "PVC Count", slug: "storageclasses/pvc-count", unit: "number" },
    {
      title: "Total Provisioned (GiB)",
      slug: "storageclasses/provisioned",
      unit: "bytes",
      scale: GIB,
    },
    {
      title: "Total Used (GiB)",
      slug: "storageclasses/used",
      unit: "bytes",
      scale: GIB,
    },
  ],
  pvs: [
    {
      title: "Capacity (GiB)",
      slug: "pvs/capacity",
      unit: "bytes",
      scale: GIB,
    },
    { title: "Phase", slug: "pvs/phase", unit: "number" },
    {
      title: "Bound PVC Usage (GiB)",
      slug: "pvs/pvc-usage",
      unit: "bytes",
      scale: GIB,
    },
    { title: "Bound PVC Inodes Used", slug: "pvs/pvc-inodes", unit: "number" },
  ],
  pvcs: [
    {
      title: "Volume Usage (GiB)",
      slug: "pvcs/usage",
      unit: "bytes",
      scale: GIB,
    },
    {
      title: "Volume Capacity (GiB)",
      slug: "pvcs/capacity",
      unit: "bytes",
      scale: GIB,
    },
    { title: "Inodes Used", slug: "pvcs/inodes", unit: "number" },
  ],
  hpas: [
    {
      title: "Current Replicas",
      slug: "hpas/current-replicas",
      unit: "number",
    },
    {
      title: "Desired Replicas",
      slug: "hpas/desired-replicas",
      unit: "number",
    },
  ],
  ingresses: [
    {
      title: "Request Rate (req/s)",
      slug: "ingresses/request-rate",
      unit: "number",
    },
    {
      title: "Error Rate (5xx/s)",
      slug: "ingresses/error-rate",
      unit: "number",
    },
  ],
  namespaces: [
    { title: "Total CPU (cores)", slug: "namespaces/cpu", unit: "cores" },
    {
      title: "Total Memory (MB)",
      slug: "namespaces/memory",
      unit: "bytes",
      scale: MIB,
    },
    {
      title: "Network Rx (KB/s)",
      slug: "namespaces/network-rx",
      unit: "number",
    },
    {
      title: "Network Tx (KB/s)",
      slug: "namespaces/network-tx",
      unit: "number",
    },
    { title: "Pod Count", slug: "namespaces/pod-count", unit: "number" },
    {
      title: "Cilium Policy Drops",
      slug: "namespaces/cilium-drops",
      unit: "number",
    },
  ],
  networkpolicies: [
    {
      title: "Cilium Forwarded Flows",
      slug: "networkpolicies/cilium-forwarded",
      unit: "number",
    },
    {
      title: "Cilium Dropped Flows",
      slug: "networkpolicies/cilium-dropped",
      unit: "number",
    },
    {
      title: "Policy Denied Drops",
      slug: "networkpolicies/policy-denied",
      unit: "number",
    },
    {
      title: "TCP Connections (SYN/s)",
      slug: "networkpolicies/tcp-syn",
      unit: "number",
    },
  ],
  ciliumnetworkpolicies: [
    {
      title: "Cilium Forwarded Flows",
      slug: "ciliumnetworkpolicies/cilium-forwarded",
      unit: "number",
    },
    {
      title: "Cilium Dropped Flows",
      slug: "ciliumnetworkpolicies/cilium-dropped",
      unit: "number",
    },
    {
      title: "Policy Denied Drops",
      slug: "ciliumnetworkpolicies/policy-denied",
      unit: "number",
    },
    {
      title: "Policy Verdicts",
      slug: "ciliumnetworkpolicies/policy-verdicts",
      unit: "number",
    },
  ],
  pdbs: [
    { title: "Current Healthy", slug: "pdbs/current-healthy", unit: "number" },
    { title: "Desired Healthy", slug: "pdbs/desired-healthy", unit: "number" },
    {
      title: "Disruptions Allowed",
      slug: "pdbs/disruptions-allowed",
      unit: "number",
    },
    { title: "Expected Pods", slug: "pdbs/expected-pods", unit: "number" },
  ],
  resourcequotas: [
    {
      title: "CPU Requests Used",
      slug: "resourcequotas/cpu-used",
      unit: "cores",
    },
    {
      title: "CPU Requests Hard Limit",
      slug: "resourcequotas/cpu-hard",
      unit: "cores",
    },
    {
      title: "Memory Requests Used (MB)",
      slug: "resourcequotas/memory-used",
      unit: "bytes",
      scale: MIB,
    },
    {
      title: "Memory Requests Hard Limit (MB)",
      slug: "resourcequotas/memory-hard",
      unit: "bytes",
      scale: MIB,
    },
    { title: "Pods Used", slug: "resourcequotas/pods-used", unit: "number" },
    {
      title: "Pods Hard Limit",
      slug: "resourcequotas/pods-hard",
      unit: "number",
    },
  ],
  limitranges: [
    {
      title: "Default CPU Limit",
      slug: "limitranges/cpu-default",
      unit: "cores",
    },
    {
      title: "Default Memory Limit (MB)",
      slug: "limitranges/memory-default",
      unit: "bytes",
      scale: MIB,
    },
    { title: "Min CPU Request", slug: "limitranges/cpu-min", unit: "cores" },
    { title: "Max CPU Limit", slug: "limitranges/cpu-max", unit: "cores" },
    {
      title: "Min Memory Request (MB)",
      slug: "limitranges/memory-min",
      unit: "bytes",
      scale: MIB,
    },
    {
      title: "Max Memory Limit (MB)",
      slug: "limitranges/memory-max",
      unit: "bytes",
      scale: MIB,
    },
  ],
  endpoints: [
    {
      title: "Available Addresses",
      slug: "endpoints/available",
      unit: "number",
    },
    {
      title: "Not Ready Addresses",
      slug: "endpoints/not-ready",
      unit: "number",
    },
  ],
  endpointslices: [
    { title: "Ready Endpoints", slug: "endpointslices/ready", unit: "number" },
    {
      title: "Serving Endpoints",
      slug: "endpointslices/serving",
      unit: "number",
    },
    {
      title: "Terminating Endpoints",
      slug: "endpointslices/terminating",
      unit: "number",
    },
  ],
  validatingwebhookconfigurations: [
    {
      title: "Admission Latency (p99, ms)",
      slug: "validatingwebhookconfigurations/latency-p99",
      unit: "number",
    },
    {
      title: "Request Rate (req/s)",
      slug: "validatingwebhookconfigurations/request-rate",
      unit: "number",
    },
    {
      title: "Rejection Rate (req/s)",
      slug: "validatingwebhookconfigurations/rejection-rate",
      unit: "number",
    },
  ],
  mutatingwebhookconfigurations: [
    {
      title: "Admission Latency (p99, ms)",
      slug: "mutatingwebhookconfigurations/latency-p99",
      unit: "number",
    },
    {
      title: "Request Rate (req/s)",
      slug: "mutatingwebhookconfigurations/request-rate",
      unit: "number",
    },
    {
      title: "Rejection Rate (req/s)",
      slug: "mutatingwebhookconfigurations/rejection-rate",
      unit: "number",
    },
  ],
};

export function hasPerformanceMetrics(kind: string): boolean {
  return Object.hasOwn(QUERIES, kind);
}
