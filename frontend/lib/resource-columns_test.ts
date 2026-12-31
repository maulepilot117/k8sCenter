import { afterAll, beforeAll, expect, setSystemTime, test } from "bun:test";
import { createElement, Fragment } from "react";
import { renderToString } from "react-dom/server";
import type { K8sResource } from "@/lib/k8s-types.ts";
import { RESOURCE_COLUMNS, workloadState } from "@/lib/resource-columns.ts";

// Ages render from the clock, so pin it.
beforeAll(() => setSystemTime(new Date("2026-01-10T12:00:00Z")));
afterAll(() => setSystemTime());

const meta = {
  name: "web-1",
  namespace: "prod",
  uid: "u",
  creationTimestamp: "2026-01-08T08:00:00Z",
};

const fixtures: Record<string, unknown> = {
  pods: {
    metadata: meta,
    spec: { nodeName: "node-a", containers: [{}, {}] },
    status: {
      phase: "Running",
      containerStatuses: [
        { ready: true, restartCount: 2 },
        { ready: false, restartCount: 1 },
      ],
    },
  },
  deployments: {
    metadata: meta,
    spec: {
      replicas: 3,
      template: { spec: { containers: [{ image: "nginx:1.27" }] } },
    },
    status: { readyReplicas: 1, availableReplicas: 2 },
  },
  services: {
    metadata: meta,
    spec: {
      type: "NodePort",
      clusterIP: "10.0.0.1",
      ports: [{ port: 80, protocol: "TCP" }, { port: 443 }],
    },
  },
  events: {
    metadata: meta,
    type: "Warning",
    reason: "BackOff",
    involvedObject: { kind: "Pod", name: "web-1" },
    message: "Back-off restarting",
    count: 4,
    lastTimestamp: "2026-01-10T11:30:00Z",
  },
  networkpolicies: {
    metadata: meta,
    spec: {
      podSelector: { matchLabels: { app: "web", tier: "fe" } },
      policyTypes: ["Ingress", "Egress"],
      ingress: [{}],
      egress: [{}, {}],
    },
  },
};

// What each cell says, in column order.
const expected: Record<string, Record<string, string>> = {
  pods: {
    name: "web-1",
    namespace: "prod",
    status: "Running",
    ready: "1/2",
    restarts: "3",
    node: "node-a",
    age: "2d",
  },
  deployments: {
    name: "web-1",
    namespace: "prod",
    status: "Progressing",
    replicas: "1/3",
    image: "nginx:1.27",
    age: "2d",
  },
  services: {
    name: "web-1",
    namespace: "prod",
    type: "NodePort",
    clusterIP: "10.0.0.1",
    ports: "80/TCP, 443/TCP",
    age: "2d",
  },
  events: {
    type: "Warning",
    reason: "BackOff",
    object: "Pod/web-1",
    message: "Back-off restarting",
    count: "4",
    lastSeen: "30m",
  },
  networkpolicies: {
    name: "web-1",
    namespace: "prod",
    podSelector: "app=web, tier=fe",
    policyTypes: "Ingress, Egress",
    rules: "3",
    age: "2d",
  },
};

function cell(kind: string, key: string, item: unknown): string {
  const col = RESOURCE_COLUMNS[kind].find((c) => c.key === key);
  return renderToString(
    createElement(Fragment, null, col?.render?.(item as K8sResource)),
  );
}

test("HPA targets skip status scans for wide lists of external metrics", () => {
  const metrics = Array.from({ length: 80 }, (_, i) => ({
    type: "External",
    external: { metric: { name: `queue-${i}` }, target: { value: "50" } },
  }));
  let reads = 0;
  const currentMetrics = metrics.map(({ type, external }) => ({
    type,
    external: { metric: external.metric, current: { value: "10" } },
    get resource() {
      reads++;
      return undefined;
    },
  }));
  expect(
    cell("hpas", "targets", { spec: { metrics }, status: { currentMetrics } }),
  ).toBe(metrics.map((m) => m.type).join(", "));
  expect(reads).toBe(0);
});

test("HPA targets keep the first resource match, zero values and gaps at both widths", () => {
  for (const length of [2, 80]) {
    const metrics = Array.from({ length }, (_, i) => ({
      type: "Resource",
      resource: { name: `resource-${i}`, target: { averageUtilization: 50 } },
    }));
    const currentMetrics = metrics
      .slice(1)
      .map(({ resource }, i) => ({
        type: "Resource",
        resource: { name: resource.name, current: { averageUtilization: i } },
      }))
      .reverse();
    const result = RESOURCE_COLUMNS.hpas
      .find((c) => c.key === "targets")
      ?.render?.({
        spec: { metrics: [...metrics, { type: "External" }] },
        status: {
          currentMetrics: [
            { type: "External", external: { metric: { name: "resource-0" } } },
            ...currentMetrics,
            {
              type: "Resource",
              resource: {
                name: "resource-1",
                current: { averageUtilization: 98 },
              },
            },
          ],
        },
      } as unknown as K8sResource);
    expect(result).toBe(
      [
        "<unknown>%/50%",
        ...metrics.slice(1).map((_, i) => `${i}%/50%`),
        "External",
      ].join(", "),
    );
  }
});

for (const [kind, cells] of Object.entries(expected)) {
  test(`${kind} cells show the resource's values`, () => {
    expect(RESOURCE_COLUMNS[kind].map((c) => c.key)).toEqual(
      Object.keys(cells),
    );
    for (const [key, text] of Object.entries(cells)) {
      expect(cell(kind, key, fixtures[kind]).replace(/<[^>]*>/g, "")).toBe(
        text,
      );
    }
  });
}

test("only a status that needs attention is filled", () => {
  expect(cell("pods", "status", fixtures.pods)).not.toContain("-dim)");
  expect(cell("deployments", "status", fixtures.deployments)).toContain(
    "--warning-dim",
  );
});

test("an image shows its name and tag, with the full reference on hover", () => {
  const image = "quay.io/argoproj/argocd:v3.6.6@sha256:abc";
  const html = cell("deployments", "image", {
    metadata: meta,
    spec: { template: { spec: { containers: [{ image }] } } },
  });
  expect(html.replace(/<[^>]*>/g, "")).toBe("argocd:v3.6.6");
  expect(html).toContain(`title="${image}"`);
});

test("workloadState reads each kind's own replica fields", () => {
  const state = (kind: string, spec: object, status: object) =>
    workloadState(kind, { metadata: meta, spec, status } as K8sResource).key;

  for (const [kind, ready] of [
    ["deployments", "availableReplicas"],
    ["statefulsets", "readyReplicas"],
    ["replicasets", "readyReplicas"],
  ]) {
    expect(state(kind, { replicas: 0 }, {})).toBe("idle");
    expect(state(kind, { replicas: 2 }, {})).toBe("failed");
    expect(state(kind, { replicas: 2 }, { [ready]: 1 })).toBe("progressing");
    expect(state(kind, { replicas: 2 }, { [ready]: 2 })).toBe("running");
  }

  const ds = (numberReady: number, desiredNumberScheduled: number) =>
    state("daemonsets", {}, { numberReady, desiredNumberScheduled });
  expect(ds(0, 0)).toBe("idle");
  expect(ds(0, 3)).toBe("failed");
  expect(ds(2, 3)).toBe("progressing");
  expect(ds(3, 3)).toBe("running");
});

test("a policy's selector names expressions, and only an empty one is all pods", () => {
  const selector = (podSelector: unknown) =>
    cell("networkpolicies", "podSelector", {
      metadata: meta,
      spec: { podSelector },
    });
  expect(
    selector({
      matchExpressions: [{ key: "tier", operator: "In", values: ["a", "b"] }],
    }),
  ).toContain("tier In a|b");
  expect(
    selector({ matchLabels: { "app.kubernetes.io/name": "web" } }),
  ).toContain(">name=web<");
  expect(selector({})).toContain("All pods");
});
