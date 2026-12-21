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
  default: () => <textarea aria-label="values" />,
}));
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

const RELEASE = {
  name: "web",
  namespace: "team-a",
  revision: 3,
  status: "deployed",
  chart: "nginx",
  chartVersion: "1.0.0",
  appVersion: "1",
  updated: new Date().toISOString(),
  description: "",
  history: [],
  resources: [],
};

interface Post {
  path: string;
  body: Record<string, unknown>;
}

function serve(posts: Post[], state: { gone: boolean }) {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method === "POST") {
      posts.push({ path, body: JSON.parse(String(init.body)) });
      return json(null, 202);
    }
    if (path.endsWith("/source")) return json({ candidates: [] });
    if (state.gone) {
      return new Response(
        JSON.stringify({
          error: {
            code: 404,
            message: "Release not found",
            reason: "release_not_found",
            extra: {
              lastWrite: {
                action: "uninstall",
                state: "succeeded",
                fromRevision: 3,
                at: "",
              },
            },
          },
        }),
        { status: 404, headers: { "Content-Type": "application/json" } },
      );
    }
    return json(RELEASE);
  }) as unknown as typeof fetch;
}

async function openDialog() {
  render(<HelmReleaseDetail namespace="team-a" name="web" pollMs={10} />);
  const btn = await waitFor(() => {
    const b = body().getByRole("button", {
      name: "Uninstall",
    }) as HTMLButtonElement;
    expect(b.disabled).toBe(false);
    return b;
  });
  await act(async () => {
    fireEvent.click(btn);
  });
  await waitFor(() =>
    body().getByText(/CustomResourceDefinitions and PersistentVolumeClaims/),
  );
  const dialog = body().getByRole("dialog");
  return dialog;
}

function confirmButton(dialog: HTMLElement) {
  const buttons = Array.from(dialog.querySelectorAll("button"));
  return buttons[buttons.length - 1] as HTMLButtonElement;
}

test("uninstall needs the typed name and sends expectRevision", async () => {
  const posts: Post[] = [];
  serve(posts, { gone: false });
  const dialog = await openDialog();
  const confirm = confirmButton(dialog);
  expect(confirm.disabled).toBe(true);
  fireEvent.change(dialog.querySelector("input") as HTMLInputElement, {
    target: { value: "web" },
  });
  await waitFor(() => expect(confirm.disabled).toBe(false));
  await act(async () => {
    fireEvent.click(confirm);
  });
  await waitFor(() => expect(posts.length).toBe(1));
  expect(posts[0].path).toEndWith("/v1/helm/releases/team-a/web/uninstall");
  expect(posts[0].body).toEqual({ expectRevision: 3 });
  await waitFor(() => body().getByText("Uninstalling…"));
});

test("uninstall progress ends on 404 and leaves for /helm", async () => {
  const state = { gone: false };
  serve([], state);
  const dialog = await openDialog();
  fireEvent.change(dialog.querySelector("input") as HTMLInputElement, {
    target: { value: "web" },
  });
  const confirm = confirmButton(dialog);
  await waitFor(() => expect(confirm.disabled).toBe(false));
  await act(async () => {
    fireEvent.click(confirm);
  });
  await waitFor(() => body().getByText("Uninstalling…"));
  expect(assigned).toEqual([]);
  state.gone = true;
  await waitFor(() => expect(assigned).toEqual(["/helm"]));
});
