import { afterAll, afterEach, expect, mock, test } from "bun:test";
import "react";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const realYamlEditor = { ...(await import("./YamlEditor.tsx")) };
mock.module("./YamlEditor.tsx", () => ({
  default: () => <textarea aria-label="values" />,
}));
const { default: HelmReleaseDetail } = await import("./HelmReleaseDetail.tsx");
const { selectedCluster } = await import("@/src/lib/cluster.ts");

afterAll(() => {
  mock.module("./YamlEditor.tsx", () => realYamlEditor);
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

function serveLinked(kind: string, ref: string, repos: unknown) {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const path = String(input);
    if (path.endsWith("/v1/helm/repositories")) return json(repos);
    if (path.endsWith("/source")) return json({ candidates: [] });
    return json({
      ...RELEASE,
      tracking: {
        ...RELEASE.tracking,
        source: { kind, ref, method: "manual" },
      },
    });
  }) as unknown as typeof fetch;
}

test("a repository link shows the repository name", async () => {
  serveLinked("repository", "7", [
    { id: 7, name: "acme", kind: "http", url: "https://charts.acme.test" },
  ]);
  render(<HelmReleaseDetail namespace="team-a" name="web" />);
  await waitFor(() => body().getByText("Repository: acme"));
});

test("a repository link falls back to its id when the name is unknown", async () => {
  serveLinked("repository", "7", []);
  render(<HelmReleaseDetail namespace="team-a" name="web" />);
  await waitFor(() => body().getByText("Repository: #7"));
});

test("an OCI link is labelled OCI registry", async () => {
  serveLinked("oci", "oci://ghcr.io/acme/charts/web", []);
  render(<HelmReleaseDetail namespace="team-a" name="web" />);
  await waitFor(() =>
    body().getByText("OCI registry: oci://ghcr.io/acme/charts/web"),
  );
});

const rev = (revision: number, status: string, description = "") => ({
  revision,
  status,
  chartVersion: revision > 1 ? "1.3.0" : "1.0.0",
  appVersion: "1",
  description,
  updated: new Date().toISOString(),
});

const BASE = {
  ...RELEASE,
  revision: 2,
  history: [rev(2, "deployed"), rev(1, "superseded")],
};

test("a Flux-managed release shows the notice and no Upgrade or Roll back", async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) =>
    String(input).endsWith("/source")
      ? json({ candidates: [] })
      : json({
          ...BASE,
          managedBy: { tool: "flux", namespace: "flux-system", name: "web" },
        })) as unknown as typeof fetch;
  render(<HelmReleaseDetail namespace="team-a" name="web" />);
  await waitFor(() => body().getByText("Managed by Flux; change it there."));
  expect(body().queryByRole("button", { name: "Upgrade" })).toBeNull();
  expect(body().queryByRole("button", { name: "Roll back" })).toBeNull();
  expect(
    body().getByRole("link", { name: "This application" }).getAttribute("href"),
  ).toBe(
    `/gitops/applications/${encodeURIComponent("flux-hr:flux-system:web")}`,
  );
});

test("an Argo CD-managed release links its application by its argo id", async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) =>
    String(input).endsWith("/source")
      ? json({ candidates: [] })
      : json({
          ...BASE,
          managedBy: { tool: "argocd", namespace: "argocd", name: "web" },
        })) as unknown as typeof fetch;
  render(<HelmReleaseDetail namespace="team-a" name="web" />);
  await waitFor(() => body().getByText(/change it there/));
  expect(
    body().getByRole("link", { name: "This application" }).getAttribute("href"),
  ).toBe(`/gitops/applications/${encodeURIComponent("argo:argocd:web")}`);
});

// Serves versions, preview and apply; `current` is what the detail GET returns.
function serveUpgrade(state: { current: unknown; gets: number }) {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (path.endsWith("/source")) return json({ candidates: [] });
    if (path.endsWith("/versions")) {
      return json({ deployed: "1.0.0", versions: ["1.3.0"] });
    }
    if (path.endsWith("/upgrade/preview")) {
      return json({
        fromVersion: "1.0.0",
        toVersion: "1.3.0",
        revision: 2,
        values: "",
        valuesDiff: "",
        valuesDiffTruncated: false,
        manifestDiff: "",
        manifestDiffTruncated: false,
        changelog: "",
        home: "",
      });
    }
    if (init?.method === "POST") return json({ revision: 2 }, 202);
    state.gets++;
    return json(state.current);
  }) as unknown as typeof fetch;
}

async function startUpgrade(maxWaitMs?: number) {
  const view = render(
    <HelmReleaseDetail
      namespace="team-a"
      name="web"
      pollMs={10}
      maxWaitMs={maxWaitMs}
    />,
  );
  fireEvent.click(
    await waitFor(() => body().getByRole("button", { name: "Upgrade" })),
  );
  const confirm = await waitFor(() => {
    const b = body().getByRole("button", {
      name: "Upgrade to 1.3.0",
    }) as HTMLButtonElement;
    expect(b.disabled).toBe(false); // the preview has landed
    return b;
  });
  await act(async () => {
    fireEvent.click(confirm);
  });
  return view;
}

test("after a 202 it polls until the revision advances, then reports the upgrade", async () => {
  const state = { current: BASE as unknown, gets: 0 };
  serveUpgrade(state);
  await startUpgrade();
  await waitFor(() => body().getByText("Upgrading…"));
  state.current = {
    ...BASE,
    revision: 3,
    history: [rev(3, "deployed"), ...BASE.history],
  };
  await waitFor(() => body().getByText("Upgraded to 1.3.0"));
});

test("a failed final status reports the history description", async () => {
  const state = { current: BASE as unknown, gets: 0 };
  serveUpgrade(state);
  await startUpgrade();
  state.current = {
    ...BASE,
    revision: 3,
    status: "failed",
    history: [rev(3, "failed", "timed out waiting"), ...BASE.history],
  };
  await waitFor(() => body().getByText("Upgrade failed: timed out waiting"));
});

test("a failed revision Helm recorded wins over the server's generic failure", async () => {
  const state = { current: BASE as unknown, gets: 0 };
  serveUpgrade(state);
  await startUpgrade();
  state.current = {
    ...BASE,
    revision: 3,
    status: "failed",
    history: [rev(3, "failed", "timed out waiting"), ...BASE.history],
    lastWrite: {
      action: "upgrade",
      state: "failed",
      fromRevision: 2,
      at: "",
      message: "Helm reported an error; the server log has the details",
    },
  };
  await waitFor(() => body().getByText("Upgrade failed: timed out waiting"));
  // The page shows the new revision, not the one it had before the upgrade.
  await waitFor(() => body().getByText("timed out waiting")); // history row 3
});

test("a write that failed before Helm recorded a revision stops polling and says why", async () => {
  const state = { current: BASE as unknown, gets: 0 };
  serveUpgrade(state);
  await startUpgrade();
  await waitFor(() => body().getByText("Upgrading…"));
  // An older failure of another run is not this one.
  state.current = {
    ...BASE,
    lastWrite: {
      action: "upgrade",
      state: "failed",
      fromRevision: 1,
      at: "",
      message: "old",
    },
  };
  await act(async () => {
    await sleep(40);
  });
  body().getByText("Upgrading…");
  state.current = {
    ...BASE,
    lastWrite: {
      action: "upgrade",
      state: "failed",
      fromRevision: 2,
      at: "",
      message:
        "The release changed before the change started; nothing was changed",
    },
  };
  await waitFor(() =>
    body().getByText(
      "Upgrade failed: The release changed before the change started; nothing was changed",
    ),
  );
  const after = state.gets;
  await act(async () => {
    await sleep(80);
  });
  expect(state.gets).toBe(after);
});

test("Roll back appears only on older revisions", async () => {
  serveUpgrade({ current: BASE, gets: 0 });
  render(<HelmReleaseDetail namespace="team-a" name="web" />);
  await waitFor(() => body().getByRole("button", { name: "Roll back" }));
  expect(body().getAllByRole("button", { name: "Roll back" }).length).toBe(1);
});

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

test("a pending-upgrade status keeps polling and keeps saying Upgrading", async () => {
  const state = { current: BASE as unknown, gets: 0 };
  serveUpgrade(state);
  await startUpgrade();
  state.current = {
    ...BASE,
    revision: 3,
    status: "pending-upgrade",
    history: [rev(3, "pending-upgrade"), ...BASE.history],
  };
  await waitFor(() => body().getByText("Upgrading…"));
  const before = state.gets;
  await act(async () => {
    await sleep(80);
  });
  expect(state.gets).toBeGreaterThan(before + 1);
  body().getByText("Upgrading…");
});

test("unmounting stops the polling", async () => {
  const state = { current: BASE as unknown, gets: 0 };
  serveUpgrade(state);
  const view = await startUpgrade();
  await waitFor(() => body().getByText("Upgrading…"));
  view.unmount();
  const after = state.gets;
  await act(async () => {
    await sleep(80);
  });
  expect(state.gets).toBe(after);
});

test("polling ends at the wait cap", async () => {
  const state = { current: BASE as unknown, gets: 0 };
  serveUpgrade(state);
  await startUpgrade(60);
  await waitFor(() => body().getByText(/Still waiting/));
  const after = state.gets;
  await act(async () => {
    await sleep(80);
  });
  expect(state.gets).toBe(after);
});

test("an empty manifest is not reported as creating nothing", async () => {
  serve();
  render(<HelmReleaseDetail namespace="team-a" name="web" />);
  await waitFor(() =>
    body().getByText("The release manifest declares no resources."),
  );
});
