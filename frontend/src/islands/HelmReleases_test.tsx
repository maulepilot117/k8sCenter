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

function listWith(tracking: Record<string, unknown>) {
  globalThis.fetch = (async () =>
    new Response(
      JSON.stringify({ data: [{ ...release("web", "team-a"), tracking }] }),
      { status: 200, headers: { "Content-Type": "application/json" } },
    )) as unknown as typeof fetch;
}

const base = { updateAvailable: false, comparable: true, lastSeen: "" };

test("a failed load shows the error and no release count", async () => {
  globalThis.fetch = (async () =>
    new Response(JSON.stringify({ error: { code: 500, message: "boom" } }), {
      status: 500,
      headers: { "Content-Type": "application/json" },
    })) as unknown as typeof fetch;
  render(<HelmReleases />);
  await waitFor(() => body().getByText(/boom|500/));
  expect(body().queryByText(/\d+ releases?$/)).toBeNull();
});

test("shows Update when a newer version exists", async () => {
  listWith({
    ...base,
    status: "linked",
    latest: "2.0.0",
    updateAvailable: true,
  });
  render(<HelmReleases />);
  await waitFor(() => body().getByText("2.0.0"));
  expect(body().getByText("Update")).toBeTruthy();
});

test("shows Pick source for an ambiguous match", async () => {
  listWith({ ...base, status: "ambiguous" });
  render(<HelmReleases />);
  const link = await waitFor(() => body().getByText("Pick source"));
  expect(link.getAttribute("href")).toBe("/helm/team-a/web#source");
});

test("a release not checked yet says so", async () => {
  listWith({ ...base, status: "pending" });
  render(<HelmReleases />);
  await waitFor(() => body().getByText("Not checked yet"));
});

test("an unreachable repository is named, and the stored latest still shows", async () => {
  listWith({
    ...base,
    status: "unreachable",
    source: {
      kind: "repo",
      ref: "https://charts.example.com",
      method: "manual",
    },
    latest: "2.0.0",
    updateAvailable: true,
  });
  render(<HelmReleases />);
  await waitFor(() => body().getByText("2.0.0"));
  expect(body().getByText("Update")).toBeTruthy();
  expect(body().getByText("Repository unreachable")).toBeTruthy();
});

test("an unreachable Artifact Hub with nothing stored says only that", async () => {
  listWith({ ...base, status: "unreachable" });
  render(<HelmReleases />);
  await waitFor(() => body().getByText("Artifact Hub unreachable"));
});

test("a failed check says so instead of looking current", async () => {
  listWith({ ...base, status: "error", latest: "2.0.0" });
  render(<HelmReleases />);
  const link = await waitFor(() => body().getByText("Check failed"));
  expect(link.getAttribute("href")).toBe("/helm/team-a/web#source");
});
