import { expect, test } from "bun:test";
import type { K8sResource } from "@/lib/k8s-types.ts";
import { body, render, setupDom } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });

const { HPAOverview, tolerancePercent } = await import("./HPAOverview.tsx");
const { getOverviewComponent } = await import(
  "@/src/components/k8s/detail/index.tsx"
);

const res = (o: unknown) => o as K8sResource;

test("HPA detail page is registered", () => {
  expect(getOverviewComponent("hpas")).toBe(HPAOverview);
});

test("tolerancePercent reads quantities as percentages", () => {
  expect(tolerancePercent("50m")).toBe("5%");
  expect(tolerancePercent("0.1")).toBe("10%");
  expect(tolerancePercent("125m")).toBe("12.5%");
  expect(tolerancePercent(undefined)).toBeUndefined();
  expect(tolerancePercent("bogus")).toBe("bogus");
});

test("HPAOverview shows scale to zero, tolerance, metrics and conditions", () => {
  const { container } = render(
    <HPAOverview
      resource={res({
        metadata: { name: "worker", namespace: "jobs" },
        spec: {
          scaleTargetRef: {
            apiVersion: "apps/v1",
            kind: "Deployment",
            name: "worker",
          },
          minReplicas: 0,
          maxReplicas: 10,
          metrics: [
            {
              type: "External",
              external: {
                metric: { name: "queue_messages_ready" },
                target: { type: "AverageValue", averageValue: "30" },
              },
            },
            {
              type: "Resource",
              resource: {
                name: "cpu",
                target: { type: "Utilization", averageUtilization: 70 },
              },
            },
          ],
          behavior: {
            scaleUp: { tolerance: "50m" },
            scaleDown: { tolerance: "100m" },
          },
        },
        status: {
          currentReplicas: 0,
          desiredReplicas: 0,
          currentMetrics: [
            {
              type: "External",
              external: {
                metric: { name: "queue_messages_ready" },
                current: { averageValue: "0" },
              },
            },
          ],
          conditions: [
            { type: "ScaledToZero", status: "True", reason: "NoLoad" },
          ],
        },
      })}
    />,
  );
  const text = container.textContent ?? "";
  expect(text).toContain("Min replicas0 (scale to zero)");
  expect(text).toContain("Scale-up tolerance5%");
  expect(text).toContain("Scale-down tolerance10%");
  expect(text).toContain("Scaled to zero");
  const link = body().getByText("Deployment/worker");
  expect(link.getAttribute("href")).toBe("/workloads/deployments/jobs/worker");
  const rows = [
    ...container.querySelectorAll("table")[0].querySelectorAll("tbody tr"),
  ].map((tr) => [...tr.querySelectorAll("td")].map((td) => td.textContent));
  expect(rows).toEqual([
    ["External", "queue_messages_ready", "0 (average)", "30 (average)"],
    ["Resource", "cpu", "-", "70%"],
  ]);
  expect(text).toContain("ScaledToZero");
});

test("wide HPA detail tolerates an unrelated partial metric status", () => {
  const metrics = Array.from({ length: 64 }, (_, i) => ({
    type: "Resource",
    resource: { name: `device-${i}`, target: { averageUtilization: 55 } },
  }));
  const currentMetrics = metrics.map(({ type, resource }) => ({
    type,
    resource: { name: resource.name, current: { averageUtilization: 45 } },
  }));
  const { container } = render(
    <HPAOverview
      resource={res({
        spec: { metrics },
        status: {
          currentMetrics: [
            ...currentMetrics,
            { type: "External", external: {} },
          ],
        },
      })}
    />,
  );
  const values = [...container.querySelectorAll("tbody tr td:nth-child(3)")];
  expect(values.map((cell) => cell.textContent)).toEqual(
    metrics.map(() => "45%"),
  );
});

test("wide HPA detail matches metric type and container, preserving the first duplicate", () => {
  const metrics = Array.from({ length: 80 }, (_, i) => ({
    type: "ContainerResource",
    containerResource: {
      name: "cpu",
      container: `c-${i}`,
      target: { averageUtilization: 55 },
    },
  }));
  const currentMetrics = metrics
    .slice(1)
    .map(({ type, containerResource }, i) => ({
      type,
      containerResource: {
        ...containerResource,
        current: { averageUtilization: i },
      },
    }))
    .reverse();
  const { container } = render(
    <HPAOverview
      resource={res({
        spec: { metrics },
        status: {
          currentMetrics: [
            {
              type: "External",
              external: {
                metric: { name: "cpu (c-0)" },
                current: { value: "wrong" },
              },
            },
            ...currentMetrics,
            {
              ...currentMetrics[0],
              containerResource: {
                ...currentMetrics[0].containerResource,
                current: { averageUtilization: 99 },
              },
            },
          ],
        },
      })}
    />,
  );
  const current = [
    ...container.querySelectorAll("tbody tr td:nth-child(3)"),
  ].map((cell) => cell.textContent);
  expect(current).toEqual(["-", ...metrics.slice(1).map((_, i) => `${i}%`)]);
});

test("HPAOverview on an older cluster hides tolerance and the scale-to-zero badge", () => {
  const { container } = render(
    <HPAOverview
      resource={res({
        metadata: { name: "web", namespace: "shop" },
        spec: {
          scaleTargetRef: {
            apiVersion: "apps/v1",
            kind: "Deployment",
            name: "web",
          },
          maxReplicas: 5,
        },
        status: { currentReplicas: 2, desiredReplicas: 3 },
      })}
    />,
  );
  const text = container.textContent ?? "";
  expect(text).toContain("Min replicas1");
  expect(text).toContain("Desired replicas3");
  expect(text).not.toContain("Tolerance");
  expect(text).not.toContain("Scaled to zero");
  expect(container.querySelector("table")).toBeNull();
});

test("HPAOverview shows ContainerResource, Pods and Object metrics with their own values", () => {
  const { container } = render(
    <HPAOverview
      resource={res({
        metadata: { name: "api", namespace: "shop" },
        spec: {
          scaleTargetRef: {
            apiVersion: "apps/v1",
            kind: "Deployment",
            name: "api",
          },
          maxReplicas: 8,
          metrics: [
            {
              type: "ContainerResource",
              containerResource: {
                name: "cpu",
                container: "app",
                target: { type: "Utilization", averageUtilization: 60 },
              },
            },
            {
              type: "ContainerResource",
              containerResource: {
                name: "memory",
                container: "app",
                target: { type: "AverageValue", averageValue: "512Mi" },
              },
            },
            {
              type: "Pods",
              pods: {
                metric: { name: "rps" },
                target: { type: "AverageValue", averageValue: "100" },
              },
            },
            {
              type: "Object",
              object: {
                metric: { name: "hits" },
                target: { type: "Value", value: "2k" },
              },
            },
          ],
        },
        status: {
          currentReplicas: 3,
          desiredReplicas: 3,
          currentMetrics: [
            {
              type: "ContainerResource",
              containerResource: {
                name: "memory",
                container: "app",
                current: { averageValue: "300Mi" },
              },
            },
            {
              type: "ContainerResource",
              containerResource: {
                name: "cpu",
                container: "app",
                current: { averageUtilization: 41 },
              },
            },
            {
              type: "Object",
              object: { metric: { name: "hits" }, current: { value: "1500" } },
            },
          ],
          conditions: [{ type: "ScaledToZero", status: "False" }],
        },
      })}
    />,
  );
  const rows = [
    ...container.querySelectorAll("table")[0].querySelectorAll("tbody tr"),
  ].map((tr) => [...tr.querySelectorAll("td")].map((td) => td.textContent));
  expect(rows).toEqual([
    ["ContainerResource", "cpu (app)", "41%", "60%"],
    ["ContainerResource", "memory (app)", "300Mi (average)", "512Mi (average)"],
    ["Pods", "rps", "-", "100 (average)"],
    ["Object", "hits", "1500", "2k"],
  ]);
  expect(container.textContent).not.toContain("Scaled to zero");
});
