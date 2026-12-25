import { expect, test } from "bun:test";
import { parse } from "yaml";
import { template, wizardDraft } from "./workload-draft.ts";

const w = {
  namespace: "dev",
  deployment: "on",
  service: "no",
  serviceAccount: "yes",
  images: ["web:v1", "web:v2"],
  maxReplicas: 2,
  maxCpuMillis: 200,
  maxMemoryBytes: 134217728,
  ports: [8080],
};
const source = JSON.stringify({
  apiVersion: "apps/v1",
  kind: "Deployment",
  metadata: {
    name: "on",
    namespace: "dev",
    labels: { app: "on" },
    creationTimestamp: null,
  },
  spec: {
    replicas: 2,
    selector: { matchLabels: { app: "on" } },
    template: {
      metadata: { labels: { app: "on" } },
      spec: {
        containers: [
          {
            name: "on",
            image: "web:v2",
            resources: { requests: { cpu: "100m" } },
          },
        ],
      },
    },
  },
  status: {},
});
test("generated strings survive Kubernetes YAML 1.1 resolution", () => {
  const [dep, svc] = template(w, true)
    .split("---\n")
    .map((s) => parse(s, { version: "1.1" }));
  expect(dep.metadata.name).toBe("on");
  expect(dep.spec.template.spec.serviceAccountName).toBe("yes");
  expect(svc.metadata.name).toBe("no");
  expect(svc.spec.selector).toEqual(dep.spec.selector.matchLabels);
});
test("wizard copy preserves inputs and fills required policy defaults", () => {
  const draft = parse(wizardDraft(source, w)!, { version: "1.1" });
  expect(draft.spec.replicas).toBe(2);
  expect(draft.metadata).toEqual({
    name: "on",
    namespace: "dev",
    labels: { "app.kubernetes.io/name": "on" },
  });
  expect(draft.spec.selector.matchLabels).toEqual(draft.metadata.labels);
  expect(draft.spec.template.metadata.labels).toEqual(draft.metadata.labels);
  expect(draft.spec.template.spec).toMatchObject({
    automountServiceAccountToken: false,
    serviceAccountName: "yes",
  });
  expect(draft.spec.template.spec.containers[0]).toMatchObject({
    image: "web:v2",
    resources: {
      requests: { cpu: "100m", memory: "134217728" },
      limits: { cpu: "200m", memory: "134217728" },
    },
  });
  expect(draft.status).toBeUndefined();
});
test("wizard conversion refuses another target, invalid YAML or custom selectors", () => {
  expect(wizardDraft(source, { ...w, namespace: "other" })).toBeUndefined();
  expect(wizardDraft("invalid: [", w)).toBeUndefined();
  expect(wizardDraft(source.replaceAll('"app"', '"other"'), w)).toBeUndefined();
});
