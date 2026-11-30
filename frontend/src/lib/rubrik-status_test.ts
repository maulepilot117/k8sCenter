import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import type { RubrikStatus } from "@/lib/rubrik-types.ts";
import { setupDom } from "@/src/test-utils/render.tsx";

/**
 * The Rubrik status store: one read per cluster, a 404 is "disabled", any
 * other failure an error that keeps the last known on/off answer, an older
 * read never overwrites a newer one, and a cluster switch reads again once a
 * consumer has started the store. fetch is routed by URL; the status reply
 * is set per test.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const {
  ensureRubrikStatus,
  loadRubrikStatus,
  reloadRubrikStatus,
  resetRubrikStatusForTest,
  rubrikNavVisible,
  rubrikStatus,
} = await import("./rubrik-status.ts");
const { selectedCluster, switchCluster } = await import("./cluster.ts");

const STATUS = "/api/v1/rubrik/status";

function status(): RubrikStatus {
  return {
    enabled: true,
    preview: true,
    writesEnabled: false,
    cluster: { id: "local", state: "not_set_up" },
  };
}

const reply = (code: number, payload: unknown): Response =>
  new Response(JSON.stringify(payload), {
    status: code,
    headers: { "Content-Type": "application/json" },
  });

const settle = () => new Promise((r) => setTimeout(r, 0));

let statusReply: () => Response | Promise<Response> = () =>
  reply(200, { data: status() });
let statusCalls: { cluster: string | null }[] = [];

beforeEach(() => {
  resetRubrikStatusForTest();
  statusCalls = [];
  statusReply = () => reply(200, { data: status() });
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = String(input);
    if (url === STATUS) {
      const headers = new Headers(init?.headers);
      statusCalls.push({ cluster: headers.get("X-Cluster-ID") });
      return statusReply();
    }
    return reply(404, { error: { code: 404, message: "not routed" } });
  }) as unknown as typeof globalThis.fetch;
});

afterEach(() => {
  resetRubrikStatusForTest();
});

afterAll(() => {
  globalThis.fetch = bunFetch;
});

test("nothing is read until a consumer starts the store", () => {
  expect(statusCalls.length).toBe(0);
  expect(rubrikStatus.value.kind).toBe("loading");
  expect(rubrikNavVisible.value).toBe(false);
});

test("an enabled status is stored and known on", async () => {
  await loadRubrikStatus("local");
  expect(rubrikStatus.value).toEqual({ kind: "enabled", status: status() });
  expect(rubrikNavVisible.value).toBe(true);
  expect(statusCalls).toEqual([{ cluster: "local" }]);
});

test("a 404 status reports disabled and known off", async () => {
  statusReply = () =>
    reply(404, { error: { code: 404, message: "404 page not found" } });
  await loadRubrikStatus("local");
  expect(rubrikStatus.value.kind).toBe("disabled");
  expect(rubrikNavVisible.value).toBe(false);
});

test("a 500 status before any answer reports an error and stays unknown", async () => {
  statusReply = () => reply(500, { error: { code: 500, message: "boom" } });
  await loadRubrikStatus("local");
  expect(rubrikStatus.value).toEqual({ kind: "error", httpStatus: 500 });
  expect(rubrikNavVisible.value).toBe(false);
});

test("a failed read after an enabled one keeps the last known answer", async () => {
  await loadRubrikStatus("local");
  expect(rubrikNavVisible.value).toBe(true);
  statusReply = () => reply(502, { error: { code: 502, message: "boom" } });
  await reloadRubrikStatus();
  expect(rubrikStatus.value).toEqual({ kind: "error", httpStatus: 502 });
  expect(rubrikNavVisible.value).toBe(true);
});

test("a slow older read does not overwrite a newer answer", async () => {
  let releaseOld!: (r: Response) => void;
  const old = new Promise<Response>((r) => {
    releaseOld = r;
  });
  const queue: (() => Response | Promise<Response>)[] = [
    () => old,
    () => reply(404, { error: { code: 404, message: "404 page not found" } }),
  ];
  statusReply = () => {
    const next = queue.shift();
    if (!next) throw new Error("unexpected status read");
    return next();
  };
  const first = loadRubrikStatus("local");
  await loadRubrikStatus("local");
  expect(rubrikStatus.value.kind).toBe("disabled");
  releaseOld(reply(200, { data: status() }));
  await first;
  expect(rubrikStatus.value.kind).toBe("disabled");
  expect(rubrikNavVisible.value).toBe(false);
});

test("a started store reads once, and again for the new cluster on a switch", async () => {
  const start = selectedCluster.value;
  ensureRubrikStatus();
  ensureRubrikStatus();
  await settle();
  expect(statusCalls.map((c) => c.cluster)).toEqual([start]);
  try {
    switchCluster("c-two", "gen-1");
    await settle();
    expect(statusCalls.map((c) => c.cluster)).toEqual([start, "c-two"]);
    // The same id re-registered (a new generation) is still a switch.
    switchCluster("c-two", "gen-2");
    await settle();
    expect(statusCalls.map((c) => c.cluster)).toEqual([
      start,
      "c-two",
      "c-two",
    ]);
  } finally {
    switchCluster(start, "local");
    await settle();
  }
});
