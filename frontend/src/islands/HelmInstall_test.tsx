import {
  afterAll,
  afterEach,
  beforeEach,
  expect,
  mock,
  spyOn,
  test,
} from "bun:test";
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
  default: (props: { value: string; onChange?: (v: string) => void }) => (
    <textarea
      aria-label="values"
      value={props.value}
      onChange={(e) => props.onChange?.(e.currentTarget.value)}
    />
  ),
}));
const { default: HelmInstall } = await import("./HelmInstall.tsx");
const { default: HelmReleaseDetail } = await import("./HelmReleaseDetail.tsx");
afterAll(() => {
  globalThis.fetch = bunFetch;
  mock.module("./YamlEditor.tsx", () => realYamlEditor);
});

let assigned: string[] = [];
let assignSpy: ReturnType<typeof spyOn> | undefined;
beforeEach(() => {
  assigned = [];
  assignSpy = spyOn(globalThis.location, "assign").mockImplementation(
    (to: string | URL) => {
      assigned.push(String(to));
    },
  );
});
afterEach(() => assignSpy?.mockRestore());

interface Post {
  path: string;
  body: Record<string, unknown>;
}

function bad(message: string, reason: string, status: number) {
  return new Response(
    JSON.stringify({ error: { code: status, message, reason } }),
    { status, headers: { "Content-Type": "application/json" } },
  );
}

function serve(posts: Post[], installReply?: Response) {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method !== "POST") {
      if (path.includes("/resources/namespaces")) {
        return json([
          { metadata: { name: "default" } },
          { metadata: { name: "team-a" } },
        ]);
      }
      return json([]); // repositories, Artifact Hub search
    }
    const b = JSON.parse(String(init.body));
    posts.push({ path, body: b });
    if (path.endsWith("/charts/versions")) {
      return json({ versions: ["2.0.0", "1.0.0"] });
    }
    if (path.endsWith("/charts/defaults")) {
      return json({
        values: `replicas: 1 # ${b.version}\n`,
        chartDigest: "sha-defaults",
        description: "A web server",
        home: "",
      });
    }
    if (path.endsWith("/install/preview")) {
      return json({
        manifest: "kind: Deployment\n",
        manifestTruncated: false,
        notes: "Thanks for installing",
        chartDigest: "sha-preview",
      });
    }
    return installReply ?? json(null, 202);
  }) as unknown as typeof fetch;
}

/** Fills a public-repository source, waits for the defaults, previews. */
async function fillAndPreview() {
  render(<HelmInstall />);
  fireEvent.change(await waitFor(() => body().getByLabelText("Source")), {
    target: { value: "repo" },
  });
  fireEvent.change(body().getByLabelText("Repository URL"), {
    target: { value: "https://charts.example.com" },
  });
  fireEvent.change(body().getByLabelText("Chart"), {
    target: { value: "nginx" },
  });
  await waitFor(() =>
    expect((body().getByLabelText("values") as HTMLTextAreaElement).value).toBe(
      "replicas: 1 # 2.0.0\n",
    ),
  );
  expect(
    (body().getByLabelText("Release name") as HTMLInputElement).value,
  ).toBe("nginx");
  const previewBtn = await waitFor(() => {
    const b = body().getByRole("button", {
      name: "Preview",
    }) as HTMLButtonElement;
    expect(b.disabled).toBe(false);
    return b;
  });
  await act(async () => {
    fireEvent.click(previewBtn);
  });
  await waitFor(() => body().getByText("Thanks for installing"));
  return waitFor(() => {
    const b = body().getByRole("button", {
      name: "Install",
    }) as HTMLButtonElement;
    expect(b.disabled).toBe(false); // the preview has landed
    return b;
  });
}

test("install is disabled until a preview matches the inputs", async () => {
  serve([]);
  const install = await fillAndPreview();
  fireEvent.change(body().getByLabelText("values"), {
    target: { value: "replicas: 3\n" },
  });
  expect(install.disabled).toBe(true);
  fireEvent.change(body().getByLabelText("values"), {
    target: { value: "replicas: 1 # 2.0.0\n" },
  });
  expect(install.disabled).toBe(false);
  fireEvent.change(body().getByLabelText("Release name"), {
    target: { value: "web" },
  });
  expect(install.disabled).toBe(true);
});

test("install posts the previewed digest", async () => {
  const posts: Post[] = [];
  serve(posts);
  const install = await fillAndPreview();
  await act(async () => {
    fireEvent.click(install);
  });
  await waitFor(() =>
    expect(assigned).toEqual(["/helm/default/nginx?installing=1"]),
  );
  const sent = posts.find((p) => p.path.endsWith("/v1/helm/install"));
  expect(sent?.body).toEqual({
    namespace: "default",
    name: "nginx",
    source: {
      kind: "repo",
      ref: "https://charts.example.com",
      chart: "nginx",
    },
    version: "2.0.0",
    values: "replicas: 1 # 2.0.0\n",
    chartDigest: "sha-preview",
  });
});

test("a 409 release_exists shows its message and keeps the form", async () => {
  serve([], bad("A release named nginx already exists", "release_exists", 409));
  const install = await fillAndPreview();
  await act(async () => {
    fireEvent.click(install);
  });
  await waitFor(() => body().getByText("A release named nginx already exists"));
  expect(assigned).toEqual([]);
  expect(
    (body().getByLabelText("Release name") as HTMLInputElement).value,
  ).toBe("nginx");
  expect((body().getByLabelText("values") as HTMLTextAreaElement).value).toBe(
    "replicas: 1 # 2.0.0\n",
  );
});

test("install progress ends with the failure from a 404's lastWrite", async () => {
  let gets = 0;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    if (String(input).endsWith("/source")) {
      return bad("Helm release not found", "", 404);
    }
    gets++;
    const lastWrite =
      gets < 3
        ? { action: "install", state: "running", fromRevision: 0, at: "" }
        : {
            action: "install",
            state: "failed",
            fromRevision: 0,
            at: "",
            message: "Helm reported an error",
          };
    return new Response(
      JSON.stringify({
        error: {
          code: 404,
          message: "Release not found",
          reason: "release_not_found",
          extra: { lastWrite },
        },
      }),
      { status: 404, headers: { "Content-Type": "application/json" } },
    );
  }) as unknown as typeof fetch;
  render(
    <HelmReleaseDetail namespace="team-a" name="web" installing pollMs={10} />,
  );
  await waitFor(() => body().getByText("Installing…"));
  expect(body().queryByText("Helm release not found.")).toBeNull();
  await waitFor(() =>
    body().getByText("Install failed: Helm reported an error"),
  );
});

test("a failed defaults load leaves no old values and clears on a new chart", async () => {
  serve([]);
  const served = globalThis.fetch;
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const b = init?.body ? JSON.parse(String(init.body)) : null;
    if (
      String(input).endsWith("/charts/defaults") &&
      b?.source?.chart === "redis"
    ) {
      return bad("The chart could not be read", "", 502);
    }
    return served(input, init);
  }) as unknown as typeof fetch;
  await fillAndPreview();
  const values = () =>
    (body().getByLabelText("values") as HTMLTextAreaElement).value;
  fireEvent.change(body().getByLabelText("Chart"), {
    target: { value: "redis" },
  });
  await waitFor(() => body().getByText("The chart could not be read"));
  expect(values()).toBe("");
  fireEvent.change(body().getByLabelText("Chart"), {
    target: { value: "nginx" },
  });
  await waitFor(() => expect(values()).toBe("replicas: 1 # 2.0.0\n"));
  expect(body().queryByText("The chart could not be read")).toBeNull();
});

test("install progress drops ?installing=1 so a reload does not restart it", async () => {
  globalThis.history.replaceState(
    null,
    "",
    "/helm/team-a/web?installing=1&x=2#top",
  );
  globalThis.fetch = (async () =>
    bad(
      "Release not found",
      "release_not_found",
      404,
    )) as unknown as typeof fetch;
  render(
    <HelmReleaseDetail namespace="team-a" name="web" installing pollMs={10} />,
  );
  await waitFor(() => body().getByText("Installing…"));
  expect(globalThis.location.pathname).toBe("/helm/team-a/web");
  expect(globalThis.location.search).toBe("?x=2");
  expect(globalThis.location.hash).toBe("#top");
});

test("a failed repository list is not shown as having none", async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) =>
    String(input).includes("/helm/repositories")
      ? bad("database is down", "", 500)
      : json([])) as unknown as typeof fetch;
  render(<HelmInstall />);
  fireEvent.change(await waitFor(() => body().getByLabelText("Source")), {
    target: { value: "repository" },
  });
  await waitFor(() => body().getByText("Repositories unavailable"));
  expect(body().queryByText("No repositories yet")).toBeNull();
});
