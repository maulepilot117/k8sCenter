import { afterAll, afterEach, expect, test } from "bun:test";
import "react";
import {
  act,
  body,
  json,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: HelmReleaseDetail } = await import("./HelmReleaseDetail.tsx");
const { selectedCluster } = await import("@/src/lib/cluster.ts");

afterAll(() => {
  globalThis.fetch = bunFetch;
});

afterEach(() => {
  act(() => {
    selectedCluster.value = "local";
  });
});

const RELEASE = {
  name: "web",
  namespace: "team-a",
  revision: 1,
  status: "deployed",
  chart: "nginx",
  chartVersion: "1.0.0",
  appVersion: "1",
  updated: new Date().toISOString(),
  description: "",
  history: [],
  resources: [],
  tracking: {
    status: "unreachable",
    source: {
      kind: "repo",
      ref: "https://charts.example.com",
      method: "manual",
    },
    latest: "2.0.0",
    updateAvailable: true,
    comparable: true,
    lastSeen: new Date().toISOString(),
  },
};

function serve() {
  globalThis.fetch = (async (input: RequestInfo | URL) =>
    String(input).endsWith("/source")
      ? json({ candidates: [] })
      : json(RELEASE)) as unknown as typeof fetch;
}

const NOTICE = /another cluster/;

test("a link about another cluster says so; the same cluster shows no notice", async () => {
  serve();
  render(
    <HelmReleaseDetail namespace="team-a" name="web" linkCluster="c-remote" />,
  );
  await waitFor(() => body().getByText(NOTICE));
  act(() => {
    selectedCluster.value = "c-remote";
  });
  expect(body().queryByText(NOTICE)).toBeNull();
});

test("an unreachable repository is named in the Source section", async () => {
  serve();
  render(<HelmReleaseDetail namespace="team-a" name="web" />);
  await waitFor(() => body().getByText("Repository unreachable."));
  expect(body().queryByText(NOTICE)).toBeNull();
});
