import { parse, stringify } from "yaml";
import type { AIPlan, WorkloadChoice } from "@/lib/ai-api.ts";

type Workload = WorkloadChoice["workload"];
function asYAML(value: unknown) {
  return stringify(value, { compat: "yaml-1.1" });
}
function limitsFor(w: Workload) {
  return {
    cpu: `${Math.min(w.maxCpuMillis, 200)}m`,
    memory: String(Math.min(w.maxMemoryBytes, 134217728)),
  };
}
// Convert only the wizard's default selector on a matching target. Leave custom
// fields in place for server validation, and never overwrite the wizard YAML.
export function wizardDraft(source: string, w: Workload): string | undefined {
  try {
    const dep = parse(source, { maxAliasCount: 0 });
    if (
      dep?.apiVersion !== "apps/v1" ||
      dep.kind !== "Deployment" ||
      dep.metadata?.namespace !== w.namespace ||
      dep.metadata.name !== w.deployment
    )
      return;
    const { selector, template } = dep.spec;
    const pod = template.spec;
    if (
      pod.containers?.length !== 1 ||
      pod.serviceAccountName !== undefined ||
      pod.automountServiceAccountToken !== undefined
    )
      return;
    for (const labels of [
      dep.metadata.labels,
      selector.matchLabels,
      template.metadata.labels,
    ]) {
      if (Object.keys(labels).length !== 1 || labels.app !== w.deployment)
        return;
      delete labels.app;
      labels["app.kubernetes.io/name"] = w.deployment;
    }
    if (dep.metadata.creationTimestamp === null)
      delete dep.metadata.creationTimestamp;
    if (dep.status && !Object.keys(dep.status).length) delete dep.status;
    pod.serviceAccountName = w.serviceAccount;
    pod.automountServiceAccountToken = false;
    pod.containers[0].resources ??= {};
    const resources = pod.containers[0].resources;
    resources.limits = { ...limitsFor(w), ...resources.limits };
    resources.requests = { ...resources.limits, ...resources.requests };
    return asYAML(dep);
  } catch {
    return;
  }
}

export function template(w: WorkloadChoice["workload"], service: boolean) {
  const labels = { "app.kubernetes.io/name": w.deployment };
  const port = w.ports[0];
  const limits = limitsFor(w);
  const dep = {
    apiVersion: "apps/v1",
    kind: "Deployment",
    metadata: { name: w.deployment, namespace: w.namespace },
    spec: {
      replicas: 1,
      selector: { matchLabels: labels },
      template: {
        metadata: { labels: { ...labels } },
        spec: {
          serviceAccountName: w.serviceAccount,
          automountServiceAccountToken: false,
          containers: [
            {
              name: w.deployment,
              image: w.images[0],
              ports: [{ containerPort: port }],
              resources: { requests: { ...limits }, limits },
            },
          ],
        },
      },
    },
  };
  const yaml = asYAML(dep);
  if (!service || !w.service) return yaml;
  return (
    yaml +
    "---\n" +
    asYAML({
      apiVersion: "v1",
      kind: "Service",
      metadata: { name: w.service, namespace: w.namespace },
      spec: {
        type: "ClusterIP",
        selector: labels,
        ports: [{ port, targetPort: port }],
      },
    })
  );
}

// A reopened review has only the canonical server request. The planner,
// never this editor, supplies identity pins and allocated IPs on updates.
export function editable(plan: AIPlan) {
  return plan.items
    .map((item) => {
      const copy = structuredClone(item.request);
      const metadata = copy.metadata as Record<string, unknown>;
      delete metadata.uid;
      delete metadata.resourceVersion;
      if (copy.kind === "Service") {
        const spec = copy.spec as Record<string, unknown>;
        for (const key of [
          "clusterIP",
          "clusterIPs",
          "ipFamilies",
          "ipFamilyPolicy",
        ])
          delete spec[key];
      }
      return asYAML(copy);
    })
    .join("---\n");
}
