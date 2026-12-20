import { afterAll, afterEach, expect, test } from "bun:test";
import "react";
import {
  act,
  body,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: HelmReleases } = await import("./HelmReleases.tsx");
const { selectedNamespace } = await import("@/src/lib/namespace.ts");

afterAll(() => {
  globalThis.fetch = bunFetch;
});

afterEach(() => {
  act(() => {
    selectedNamespace.value = "all";
  });
});

function release(name: string, namespace: string) {
  return {
    name,
    namespace,
    revision: 1,
    status: "deployed",
    chart: `${name}-chart`,
    chartVersion: "1.0.0",
    appVersion: "1",
    applyMethod: "csa",
    updated: new Date().toISOString(),
  };
}

test("a slow response for the old namespace does not replace the new one", async () => {
  let releaseAll: () => void = () => {};
  const allDone = new Promise<void>((resolve) => {
    releaseAll = resolve;
  });
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(String(input), "http://localhost");
    const data = url.search.includes("namespace=team-b")
      ? [release("fresh", "team-b")]
      : (await allDone, [release("stale", "team-a")]);
    return new Response(JSON.stringify({ data }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof fetch;

  render(<HelmReleases />);
  act(() => {
    selectedNamespace.value = "team-b";
  });
  await waitFor(() => body().getByText("fresh"));

  releaseAll();
  await new Promise((r) => setTimeout(r, 20));
  expect(body().queryByText("stale")).toBeNull();
  expect(body().getByText("fresh")).toBeTruthy();
});
