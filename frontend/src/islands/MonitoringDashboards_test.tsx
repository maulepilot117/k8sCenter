import { afterEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import { fetchCurrentUser, logout } from "@/lib/auth.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";
import { interpolate } from "./monitoring-panels.ts";

const original = globalThis.fetch;
setupDom({ browser: true });
const { default: MonitoringDashboards } = await import(
  "./MonitoringDashboards.tsx"
);
afterEach(async () => {
  globalThis.fetch = (async () => json({})) as unknown as typeof fetch;
  await act(async () => {
    await logout();
  });
  globalThis.fetch = original;
  setAccessToken(null);
});

async function signIn(roles: string[]) {
  const user = {
    id: "u",
    username: "u",
    provider: "local",
    roles,
    kubernetesUsername: "u",
    kubernetesGroups: [],
  };
  setAccessToken(
    "h." +
      btoa(
        JSON.stringify({ sub: user.id, provider: user.provider, sid: "test" }),
      ) +
      ".s",
  );
  globalThis.fetch = (async () =>
    json({ user, rbac: {} })) as unknown as typeof fetch;
  await act(async () => {
    await fetchCurrentUser();
  });
}

test("non-admins do not request raw dashboard queries", async () => {
  await signIn(["viewer"]);
  let calls = 0;
  globalThis.fetch = (async () => {
    calls++;
    return json({});
  }) as unknown as typeof fetch;
  render(<MonitoringDashboards />);
  await settle();
  expect(body().getByText("Admin access required")).toBeTruthy();
  expect(calls).toBe(0);
});

test("uses bundled panels, switches resources and bounds the requested time range", async () => {
  await signIn(["admin"]);
  const calls: URL[] = [];
  const panel = {
    id: 1,
    type: "stat",
    title: "Nodes",
    gridPos: { w: 6 },
    fieldConfig: { defaults: {} },
    targets: [{ expr: "count(kube_node_info)" }],
  };
  const boards = [
    {
      uid: "cluster",
      title: "KubeCenter: Cluster Overview",
      panels: [
        panel,
        {
          ...panel,
          id: 2,
          title: "Unavailable metric",
          targets: [{ expr: "missing" }],
        },
      ],
    },
    {
      uid: "pods",
      title: "KubeCenter: Pod Detail",
      templating: { list: [{ name: "namespace" }, { name: "pod" }] },
      panels: [
        {
          ...panel,
          title: "Memory by container",
          type: "timeseries",
          targets: [
            {
              expr: 'memory{namespace="$namespace",pod="$pod"}',
              legendFormat: "{{container}}",
            },
          ],
        },
      ],
    },
  ];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = new URL(String(input), "http://localhost");
    calls.push(url);
    if (url.pathname.endsWith("/bundled")) return json(boards);
    if (url.pathname.endsWith("/status"))
      return json({ prometheus: { available: true } });
    const query = url.searchParams.get("query");
    if (query?.startsWith("group by"))
      return json({
        result: [
          { metric: { namespace: "dev", pod: "web-0" } },
          { metric: { namespace: "qa", pod: "web-1" } },
        ],
      });
    if (query === "missing")
      return json({ result: [{ metric: {}, value: [1, "NaN"] }] });
    if (url.pathname.endsWith("/query_range"))
      return json({
        result: [
          {
            metric: { container: "api" },
            values: [
              [1, "2"],
              [2, "4"],
            ],
          },
        ],
      });
    return json({ result: [{ metric: {}, value: [1, "3"] }] });
  }) as unknown as typeof fetch;
  render(<MonitoringDashboards />);
  await settle();
  expect(body().getByText("3")).toBeTruthy();
  expect(body().getByText("No data")).toBeTruthy();
  fireEvent.click(body().getByRole("button", { name: "Pod" }));
  await settle();
  expect(body().getByText("Memory by container")).toBeTruthy();
  expect(calls.at(-1)?.searchParams.get("query")).toBe(
    'memory{namespace="dev",pod="web-0"}',
  );
  fireEvent.change(body().getByLabelText("Namespace"), {
    target: { value: "qa" },
  });
  await settle();
  fireEvent.click(body().getByRole("button", { name: "6h" }));
  await settle();
  const params = calls.at(-1)?.searchParams;
  expect(params?.get("query")).toBe('memory{namespace="qa",pod="web-1"}');
  expect(params?.get("step")).toBe("180s");
  expect(
    Date.parse(params?.get("end") ?? "") -
      Date.parse(params?.get("start") ?? ""),
  ).toBe(21600000);
  expect(calls.every((u) => !u.pathname.includes("grafana/proxy"))).toBe(true);
});

test("PVC capacity follows the binding and absent measurements never become filesystem usage", async () => {
  await signIn(["admin"]);
  const path = "dashboards/pvc_detail.json";
  const embedded = await Bun.file(
    new URL(`../../../backend/internal/monitoring/${path}`, import.meta.url),
  ).text();
  const helm = await Bun.file(
    new URL(`../../../helm/kubecenter/${path}`, import.meta.url),
  ).text();
  expect(JSON.parse(embedded)).toEqual(JSON.parse(helm));
  const queries: string[] = [];
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = new URL(String(input), "http://localhost");
    if (url.pathname.endsWith("/bundled")) return json([JSON.parse(embedded)]);
    if (url.pathname.endsWith("/status"))
      return json({ prometheus: { available: true } });
    const query = url.searchParams.get("query") ?? "";
    queries.push(query);
    if (query.startsWith("group by"))
      return json({
        result: [
          {
            metric: {
              namespace: "monitoring",
              persistentvolumeclaim: "storage-loki-0",
            },
          },
          {
            metric: {
              namespace: "monitoring",
              persistentvolumeclaim: "unmeasured",
            },
          },
        ],
      });
    const absent =
      query.includes('persistentvolumeclaim="unmeasured"') &&
      query.includes("kubecenter_pvc_");
    const value = query.startsWith("100 *")
      ? "1.25"
      : query.includes("kubecenter_pvc_used_bytes")
        ? "671088640"
        : query.includes("kubecenter_pvc_inodes_used")
          ? "990"
          : "53687091200";
    return json({ result: absent ? [] : [{ metric: {}, value: [1, value] }] });
  }) as unknown as typeof fetch;
  render(<MonitoringDashboards />);
  await settle();
  expect(body().getByText("50 GiB")).toBeTruthy();
  expect(body().getByText("640 MiB")).toBeTruthy();
  expect(body().getByText("990")).toBeTruthy();
  expect(queries[0]).toContain("kube_persistentvolumeclaim_info");
  expect(
    queries.filter((q) => q.includes("kube_persistentvolume_capacity_bytes")),
  ).toHaveLength(2);
  expect(
    queries.every(
      (q) => !q.includes("kubelet_volume_stats") && !q.includes("$"),
    ),
  ).toBe(true);
  expect(
    queries
      .slice(1)
      .every(
        (q) =>
          q.includes('namespace="monitoring"') &&
          q.includes('persistentvolumeclaim="storage-loki-0"') &&
          q.includes("volumename"),
      ),
  ).toBe(true);
  fireEvent.change(body().getByLabelText("PVC"), {
    target: { value: "unmeasured" },
  });
  await settle();
  expect(body().getByText("50 GiB")).toBeTruthy();
  expect(body().getAllByText("Not measured")).toHaveLength(3);
  expect(body().queryByText("640 MiB")).toBeNull();
});

test("interpolation requires names and escapes dotted workload names only in regexes", () => {
  expect(
    interpolate('pod=~"$deployment-.*",deployment="$deployment"', {
      deployment: "app.v1",
    }),
  ).toBe('pod=~"app\\\\.v1-.*",deployment="app.v1"');
  expect(() => interpolate('pod="$pod"', {})).toThrow();
  expect(() => interpolate('pod="$pod"', { pod: 'a"' })).toThrow();
});
