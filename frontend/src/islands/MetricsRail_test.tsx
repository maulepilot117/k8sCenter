import { afterEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import {
  act,
  json,
  render,
  settle,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: MetricsRail } = await import("./MetricsRail.tsx");

afterEach(() => {
  globalThis.fetch = bunFetch;
  setAccessToken(null);
});

function stubSeries(series: (slug: string) => string[]) {
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    if (url.includes("/monitoring/status")) {
      return json({ prometheus: { available: true } });
    }
    const slug = url.split("/monitoring/queries/")[1]?.split("?")[0] ?? "";
    const values = series(slug).map((v, i) => [i * 60, v]);
    return json({ result: values.length ? [{ values }] : [] });
  }) as unknown as typeof globalThis.fetch;
}

const imageNames = (root: HTMLElement) =>
  [...root.querySelectorAll('[role="img"]')].map((e) =>
    e.getAttribute("aria-label"),
  );

test("each KPI sparkline is named for its KPI and states its latest value", async () => {
  setAccessToken("t");
  stubSeries((slug) => (slug === "pods/cpu" ? ["0.1", "0.42"] : ["1", "2"]));
  const { container } = render(<MetricsRail kind="pods" name="web" />);
  await settle();

  // The sparkline module is deferred and may still be loading on a cold test run.
  await waitFor(() => expect(imageNames(container)).toHaveLength(4));
  const names = imageNames(container);
  expect(names).toContain("CPU, latest 0.42");
  expect(names).toContain("Memory, latest 2");
  expect(names.some((n) => n?.startsWith("Trend"))).toBe(false);
});

test("a KPI with a single sample still draws its sparkline", async () => {
  setAccessToken("t");
  stubSeries((slug) => (slug === "pods/cpu" ? ["0.42"] : []));
  const { container } = render(<MetricsRail kind="pods" name="web" />);
  await settle();

  await waitFor(() =>
    expect(imageNames(container)).toEqual(["CPU, latest 0.42"]),
  );
});

test("switching accounts during a status probe cannot start chart requests under the new token", async () => {
  const token = (sub: string) =>
    `h.${btoa(JSON.stringify({ sub, provider: "local", sid: "sid" }))}.s`;
  setAccessToken(token("a"));
  const pending = Promise.withResolvers<Response>();
  const requests: AbortSignal[] = [];
  globalThis.fetch = (async (_url: string, init: RequestInit) => {
    requests.push(init.signal as AbortSignal);
    return pending.promise;
  }) as unknown as typeof fetch;
  const { container } = render(<MetricsRail kind="pods" name="web" />);
  await settle();
  await act(async () => {
    setAccessToken(token("b"));
    expect(requests[0].aborted).toBe(true);
    pending.resolve(json({ prometheus: { available: true } }));
    document.dispatchEvent(new Event("visibilitychange"));
  });
  await settle();
  expect(requests).toHaveLength(1);
  expect(imageNames(container)).toEqual([]);
});
