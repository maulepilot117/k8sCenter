import { afterAll, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import {
  body,
  fireEvent,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

/**
 * The Rubrik namespace panel (the Backups, Schedules and Restores pages open
 * it): snapshots and jobs with RSC's failure reason, a history part that
 * failed, a namespace no longer visible, a setup refusal, focus on open,
 * Escape, and each part's own fetch time. fetch is routed by method and URL;
 * each test sets the reply it needs.
 */
setupDom({ browser: true });

const { RubrikNamespacePanel } = await import("./RubrikNamespacePanel.tsx");

const bunFetch = globalThis.fetch;
afterAll(() => {
  globalThis.fetch = bunFetch;
  setAccessToken(null);
});

const FETCHED = new Date(Date.now() - 2 * 3_600_000).toISOString();
const DETAIL = "GET /api/v1/rubrik/namespaces/shop";

function object(over: Record<string, unknown> = {}) {
  return {
    family: "namespace",
    id: "obj-shop",
    name: "shop",
    coverage: { namespaces: ["shop"] },
    configuredSla: { id: "sla-gold", name: "Gold" },
    effectiveSla: { id: "sla-gold", name: "Gold" },
    compliance: "in_compliance",
    mayHoldClusterScoped: false,
    canSnapshot: false,
    canChangeSla: false,
    canRestore: false,
    snapshots: [],
    jobs: [],
    ...over,
  };
}

function detail(objects: unknown[] = [object()]) {
  return {
    namespace: {
      namespace: "shop",
      protected: true,
      compliance: "in_compliance",
      lastSnapshot: FETCHED,
      objectIds: ["obj-shop"],
      actionTargets: ["obj-shop"],
      canSnapshot: false,
      canChangeSla: false,
      canRestore: false,
    },
    freshness: { fetchedAt: FETCHED, stale: false },
    objects,
  };
}

const reply = (code: number, payload?: unknown): Response =>
  new Response(payload === undefined ? null : JSON.stringify(payload), {
    status: code,
    headers: { "Content-Type": "application/json" },
  });
const ok = (data: unknown) => reply(200, { data });
const fail = (code: number, reason: string | undefined, message: string) =>
  reply(code, { error: { code, message, reason } });

let routes: Record<string, () => Response | Promise<Response>> = {};

beforeEach(() => {
  setAccessToken("t");
  routes = { [DETAIL]: () => ok(detail()) };
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const key = `${init?.method ?? "GET"} ${String(input)}`;
    const route = routes[key];
    return route ? route() : fail(599, "unstubbed", key);
  }) as unknown as typeof globalThis.fetch;
});

/** Renders the panel for shop and lets its read settle. */
async function openPanel(onClose: () => void = () => {}) {
  const view = render(
    <RubrikNamespacePanel
      namespace="shop"
      writesEnabled={false}
      onClose={onClose}
    />,
  );
  await settle();
  return view;
}

const panel = () =>
  body().getByRole("dialog", { name: "Rubrik details for shop" });

test("the panel shows snapshots and jobs, with RSC's failure reason", async () => {
  routes[DETAIL] = () =>
    ok(
      detail([
        object({
          snapshots: [
            {
              id: "snap-1",
              time: "2026-11-25T10:00:00Z",
              expires: "2026-12-25T10:00:00Z",
            },
            { id: "snap-2", time: "2026-11-20T10:00:00Z", expired: true },
          ],
          jobs: [
            {
              id: "job-1",
              objectId: "obj-shop",
              type: "Backup",
              status: "failed",
              startTime: "2026-11-24T10:00:00Z",
              failureReason: "Volume snapshot class not found",
            },
          ],
        }),
      ]),
    );
  const view = await openPanel();
  expect(panel().textContent).toContain("Available");
  expect(panel().textContent).toContain("Expired");
  fireEvent.click(body().getByRole("tab", { name: "Jobs" }));
  expect(panel().textContent).toContain("Failed");
  expect(panel().textContent).toContain("Volume snapshot class not found");
  view.unmount();
});

test("a history part that failed says so without hiding the other", async () => {
  routes[DETAIL] = () =>
    ok(detail([object({ snapshotsError: "unreachable" })]));
  const view = await openPanel();
  body().getByText(/Snapshots could not be fetched: RSC could not be reached/);
  fireEvent.click(body().getByRole("tab", { name: "Jobs" }));
  body().getByText("No recent jobs.");
  view.unmount();
});

test("a detail 404 says the namespace is no longer visible", async () => {
  routes[DETAIL] = () => fail(404, undefined, "namespace not found");
  const view = await openPanel();
  body().getByText("This namespace is no longer visible to you in Rubrik.");
  view.unmount();
});

test("an RSC failure is named, and k8sCenter's own failure is not blamed on RSC", async () => {
  routes[DETAIL] = () => fail(502, "unreachable", "upstream");
  let view = await openPanel();
  expect(panel().textContent).toContain("RSC could not be reached");
  view.unmount();
  routes[DETAIL] = () => fail(500, undefined, "boom");
  view = await openPanel();
  expect(panel().textContent).not.toContain("RSC");
  view.unmount();
});

test("a setup refusal is explained with the setup text, not as a failure", async () => {
  routes[DETAIL] = () =>
    fail(409, "not_set_up", "Rubrik is not set up for this cluster");
  const view = await openPanel();
  expect(panel().textContent).toContain(
    "Rubrik is not set up for this cluster",
  );
  expect(panel().textContent).not.toContain("could not be loaded");
  view.unmount();
});

test("the panel takes focus when it opens, and Escape closes it", async () => {
  let closed = 0;
  const view = await openPanel(() => {
    closed++;
  });
  expect(document.activeElement?.tagName).toBe("H2");
  expect(document.activeElement?.textContent).toBe("shop");
  fireEvent.keyDown(document, { key: "Escape" });
  expect(closed).toBe(1);
  // Another key does nothing.
  fireEvent.keyDown(document, { key: "Enter" });
  expect(closed).toBe(1);
  view.unmount();
});

test("snapshots and jobs show their own fetch times", async () => {
  const minutesAgo = (m: number) =>
    new Date(Date.now() - m * 60_000).toISOString();
  routes[DETAIL] = () =>
    ok({
      ...detail([
        object({
          snapshotsFreshness: { fetchedAt: minutesAgo(4), stale: false },
          jobsFreshness: { fetchedAt: minutesAgo(9), stale: false },
        }),
      ]),
      freshness: { fetchedAt: minutesAgo(0), stale: false },
    });
  const view = await openPanel();
  body().getByText("Snapshots fetched from RSC 4m ago");
  fireEvent.click(body().getByRole("tab", { name: "Jobs" }));
  body().getByText("Jobs fetched from RSC 9m ago");
  view.unmount();
});
