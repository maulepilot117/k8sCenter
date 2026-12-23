import { afterAll, expect, mock, test } from "bun:test";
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
const { default: HelmUpgradeReview } = await import("./HelmUpgradeReview.tsx");
afterAll(() => {
  globalThis.fetch = bunFetch;
  mock.module("./YamlEditor.tsx", () => realYamlEditor);
});

const preview = (v: string) => ({
  fromVersion: "1.0.0",
  toVersion: v,
  revision: 4,
  values: "a: 1\n",
  valuesDiff: "+a: 1",
  valuesDiffTruncated: false,
  manifestDiff: "",
  manifestDiffTruncated: false,
  changelog: "Fixed things",
  home: "https://example.com",
  chartDigest: `sha-${v}`,
});

interface Post {
  path: string;
  body: Record<string, unknown>;
}

function serve(posts: Post[], applyError?: Response) {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method !== "POST") {
      return json({ deployed: "1.0.0", versions: ["1.3.0", "1.2.0"] });
    }
    const b = JSON.parse(String(init.body));
    posts.push({ path, body: b });
    if (path.endsWith("/preview")) return json(preview(b.version));
    return applyError ?? json({ revision: 4 }, 202);
  }) as unknown as typeof fetch;
}

function open(onStarted = () => {}, onConflict = () => {}) {
  render(
    <HelmUpgradeReview
      namespace="team-a"
      name="web"
      revision={4}
      currentVersion="1.0.0"
      onClose={() => {}}
      onStarted={onStarted}
      onConflict={onConflict}
    />,
  );
}

test("previews the newest version first; edits disable confirm until Preview again; confirm posts the values", async () => {
  const posts: Post[] = [];
  serve(posts);
  let started = 0;
  open(() => started++);
  const confirm = (await waitFor(() => {
    const b = body().getByRole("button", {
      name: "Upgrade to 1.3.0",
    }) as HTMLButtonElement;
    expect(b.disabled).toBe(false); // the preview has landed
    return b;
  })) as HTMLButtonElement;
  // The button is drawn once a version is chosen; wait for its preview to land.
  await waitFor(() => body().getByText("Fixed things"));
  expect(posts[0].body.version).toBe("1.3.0");
  expect(confirm.disabled).toBe(false);
  expect(
    body().getByRole("link", { name: "Chart home page" }).getAttribute("rel"),
  ).toBe("noopener noreferrer");

  fireEvent.change(body().getByLabelText("values"), {
    target: { value: "a: 2\n" },
  });
  expect(confirm.disabled).toBe(true);
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Preview again" }));
  });
  await waitFor(() => expect(posts.length).toBe(2));
  expect(posts[1].body).toEqual({ version: "1.3.0", values: "a: 2\n" });
  await waitFor(() => expect(confirm.disabled).toBe(false));

  await act(async () => {
    fireEvent.click(confirm);
  });
  await waitFor(() => expect(started).toBe(1));
  expect(posts[2].body).toEqual({
    version: "1.3.0",
    values: "a: 2\n",
    expectRevision: 4,
    chartDigest: "sha-1.3.0",
  });
});

test("a 409 release_changed shows its message", async () => {
  serve(
    [],
    new Response(
      JSON.stringify({
        error: {
          code: 409,
          message: "Release changed",
          reason: "release_changed",
        },
      }),
      { status: 409, headers: { "Content-Type": "application/json" } },
    ),
  );
  let conflicts = 0;
  open(
    () => {},
    () => conflicts++,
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
  await waitFor(() => body().getByText("Release changed"));
  expect(conflicts).toBe(1);
});

function bad(message: string, reason: string, status = 400, extra?: object) {
  return new Response(
    JSON.stringify({ error: { code: status, message, reason, extra } }),
    { status, headers: { "Content-Type": "application/json" } },
  );
}

test("a failed Preview again keeps the edited text, the diffs and the error, with Confirm disabled", async () => {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method !== "POST") {
      return json({ deployed: "1.0.0", versions: ["1.3.0", "1.2.0"] });
    }
    const b = JSON.parse(String(init.body));
    if (path.endsWith("/preview")) {
      return b.values === undefined
        ? json(preview(b.version))
        : bad("bad values", "invalid_values");
    }
    return json({ revision: 4 }, 202);
  }) as unknown as typeof fetch;
  open();
  const confirm = (await waitFor(() => {
    const b = body().getByRole("button", {
      name: "Upgrade to 1.3.0",
    }) as HTMLButtonElement;
    expect(b.disabled).toBe(false); // the preview has landed
    return b;
  })) as HTMLButtonElement;
  fireEvent.change(body().getByLabelText("values"), {
    target: { value: "a: [\n" },
  });
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Preview again" }));
  });
  await waitFor(() => body().getByText("bad values"));
  expect((body().getByLabelText("values") as HTMLTextAreaElement).value).toBe(
    "a: [\n",
  );
  body().getByRole("button", { name: "Preview again" });
  body().getByText("+a: 1");
  expect(confirm.disabled).toBe(true);
});

test("a chart's refusal shows its message and the current values, to edit and preview again", async () => {
  const sent: Record<string, unknown>[] = [];
  globalThis.fetch = (async (_: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method !== "POST") {
      return json({ deployed: "1.0.0", versions: ["1.3.0"] });
    }
    const b = JSON.parse(String(init.body));
    sent.push(b);
    if (b.values !== undefined) return json(preview(b.version));
    return new Response(
      JSON.stringify({
        error: {
          code: 422,
          message: "The chart refused: set ack=true",
          reason: "chart_refused",
          extra: { values: "a: 1\n" },
        },
      }),
      { status: 422, headers: { "Content-Type": "application/json" } },
    );
  }) as unknown as typeof fetch;
  open();
  await waitFor(() => body().getByText("The chart refused: set ack=true"));
  const confirm = body().getByRole("button", {
    name: "Upgrade to 1.3.0",
  }) as HTMLButtonElement;
  expect(confirm.disabled).toBe(true);
  const editor = body().getByLabelText("values") as HTMLTextAreaElement;
  expect(editor.value).toBe("a: 1\n");
  fireEvent.change(editor, { target: { value: "a: 1\nack: true\n" } });
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Preview again" }));
  });
  await waitFor(() => expect(confirm.disabled).toBe(false));
  expect(sent).toEqual([
    { version: "1.3.0" },
    { version: "1.3.0", values: "a: 1\nack: true\n" },
  ]);
});

// 1.3.0 previews once, then its source goes down; 1.2.0 always refuses,
// answering with values other than the ones 1.3.0 was previewed with.
function serveRefusing(posts: Post[]) {
  const source = { down: false };
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method !== "POST") {
      return json({ deployed: "1.0.0", versions: ["1.3.0", "1.2.0"] });
    }
    const b = JSON.parse(String(init.body));
    posts.push({ path, body: b });
    if (path.endsWith("/preview") && b.version === "1.2.0") {
      return bad("refused", "chart_refused", 422, {
        values: b.values ?? "a: 9\n",
      });
    }
    if (path.endsWith("/preview") && source.down) {
      return bad("unreachable", "", 502);
    }
    return path.endsWith("/preview") ? json(preview(b.version)) : json({}, 202);
  }) as unknown as typeof fetch;
  return source;
}

const choose = (version: string) =>
  act(async () => {
    fireEvent.change(body().getByLabelText(/^Version/), {
      target: { value: version },
    });
  });
const editor = () => body().getByLabelText("values") as HTMLTextAreaElement;
const confirmFor = (version: string) =>
  body().getByRole("button", {
    name: `Upgrade to ${version}`,
  }) as HTMLButtonElement;

test("a refusal drops the older preview, so its version cannot be confirmed with other values", async () => {
  const source = serveRefusing([]);
  open();
  await waitFor(() => body().getByText("Fixed things"));
  await choose("1.2.0");
  await waitFor(() => body().getByText("refused"));
  expect(editor().value).toBe("a: 9\n");
  source.down = true;
  await choose("1.3.0");
  await waitFor(() => body().getByText("unreachable"));
  expect(confirmFor("1.3.0").disabled).toBe(true);
});

test("choosing another version keeps values already edited and previewed", async () => {
  const posts: Post[] = [];
  const source = serveRefusing(posts);
  open();
  await waitFor(() => body().getByText("Fixed things"));
  fireEvent.change(editor(), { target: { value: "a: 2\n" } });
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Preview again" }));
  });
  await waitFor(() => expect(confirmFor("1.3.0").disabled).toBe(false));
  await choose("1.2.0");
  await waitFor(() => body().getByText("refused"));
  expect(posts.at(-1)?.body).toEqual({ version: "1.2.0", values: "a: 2\n" });
  expect(editor().value).toBe("a: 2\n");
  // 1.3.0's changelog and diff are not shown as if they were 1.2.0's.
  expect(body().queryByText("Fixed things")).toBeNull();
  expect(body().queryByText("+a: 1")).toBeNull();
  // Back on the version previewed with them, they are still what is applied.
  source.down = true;
  await choose("1.3.0");
  await waitFor(() => body().getByText("unreachable"));
  body().getByText("Fixed things");
  await act(async () => {
    fireEvent.click(confirmFor("1.3.0"));
  });
  expect(posts.at(-1)?.body.values).toBe("a: 2\n");
});

test("a chart that writes its version with a v can be reviewed and upgraded", async () => {
  // Artifact Hub lists cert-manager's v1.3.0 as 1.3.0.
  const posts: Post[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method !== "POST") {
      return json({ deployed: "v1.0.0", versions: ["1.3.0"] });
    }
    posts.push({ path, body: JSON.parse(String(init.body)) });
    return path.endsWith("/preview")
      ? json(preview("v1.3.0"))
      : json({ revision: 4 }, 202);
  }) as unknown as typeof fetch;
  open();
  await waitFor(() => body().getByText("Fixed things"));
  await act(async () => {
    fireEvent.click(confirmFor("1.3.0"));
  });
  expect(posts.at(-1)?.path).toEndWith("/upgrade");
  expect(posts.at(-1)?.body.version).toBe("1.3.0");
});

test("Confirm stays disabled until the preview of a newly chosen version lands", async () => {
  let release: (r: Response) => void = () => {};
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method !== "POST") {
      return json({ deployed: "1.0.0", versions: ["1.3.0", "1.2.0"] });
    }
    const b = JSON.parse(String(init.body));
    if (path.endsWith("/preview") && b.version === "1.2.0") {
      return new Promise<Response>((r) => {
        release = r;
      });
    }
    return path.endsWith("/preview") ? json(preview(b.version)) : json({}, 202);
  }) as unknown as typeof fetch;
  open();
  await waitFor(() => body().getByRole("button", { name: "Upgrade to 1.3.0" }));
  fireEvent.change(body().getByLabelText(/Version/), {
    target: { value: "1.2.0" },
  });
  const confirm = body().getByRole("button", {
    name: "Upgrade to 1.2.0",
  }) as HTMLButtonElement;
  expect(confirm.disabled).toBe(true);
  await act(async () => {
    release(json(preview("1.2.0")));
  });
  await waitFor(() => expect(confirm.disabled).toBe(false));
});

test("Escape and the backdrop do not close the review while the upgrade is being sent", async () => {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method !== "POST")
      return json({ deployed: "1", versions: ["1.3.0"] });
    if (path.endsWith("/preview")) return json(preview("1.3.0"));
    return new Promise<Response>(() => {});
  }) as unknown as typeof fetch;
  let closed = 0;
  render(
    <HelmUpgradeReview
      namespace="team-a"
      name="web"
      revision={4}
      currentVersion="1.0.0"
      onClose={() => closed++}
      onStarted={() => {}}
    />,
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
  fireEvent.keyDown(document, { key: "Escape" });
  fireEvent.click(body().getByRole("dialog").parentElement as Element);
  expect(closed).toBe(0);
});

test("an empty version list blames the source, not 'other' versions", async () => {
  globalThis.fetch = (async () =>
    json({ deployed: "1.0.0", versions: [] })) as unknown as typeof fetch;
  open();
  await waitFor(() =>
    body().getByText("The source publishes no stable versions of this chart."),
  );
});
