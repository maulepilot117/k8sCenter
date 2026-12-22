import { afterAll, afterEach, expect, mock, test } from "bun:test";
import { within } from "@testing-library/react";
import "react";
import {
  act,
  body,
  fireEvent,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

// A stub fetch replaces Bun's; capture the original before setupDom swaps in
// happy-dom's and put exactly that back afterwards.
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const toasts: Array<{ message: string; type: string }> = [];
// bun shares modules across test files; keep the real store and put it back.
const realToastStore = {
  ...(await import("@/src/lib/toast-store.ts")),
};
mock.module("@/src/lib/toast-store.ts", () => ({
  ...realToastStore,
  showToast: (message: string, type = "info") => {
    toasts.push({ message, type });
  },
}));

const { default: CRDResourceList } = await import("./CRDResourceList.tsx");
const { selectedNamespace } = await import("@/src/lib/namespace.ts");

afterAll(() => {
  mock.module("@/src/lib/toast-store.ts", () => realToastStore);
  globalThis.fetch = bunFetch;
});

interface Call {
  method: string;
  path: string;
}

let calls: Call[] = [];

const meta = {
  info: {
    group: "example.io",
    version: "v1",
    kind: "Widget",
    scope: "Namespaced",
    served: true,
    additionalPrinterColumns: [
      { name: "Size", type: "string", jsonPath: ".spec.size" },
    ],
  },
};

function item(name: string, ns: string, ready: "True" | "False" | null) {
  return {
    metadata: {
      name,
      namespace: ns,
      uid: `uid-${name}`,
      creationTimestamp: new Date().toISOString(),
    },
    spec: { size: `size-${name}` },
    status: ready ? { conditions: [{ type: "Ready", status: ready }] } : {},
  };
}

function stubFetch() {
  calls = [];
  toasts.length = 0;
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost");
    const path = url.pathname + url.search;
    const method = init?.method ?? "GET";
    calls.push({ method, path });
    let payload: unknown = { data: null };
    if (method === "DELETE") {
      payload = { data: {} };
    } else if (path.includes("/extensions/crds/")) {
      payload = { data: meta };
    } else if (path.includes("/extensions/resources/")) {
      payload = {
        data: path.includes("/team-b?")
          ? [item("gamma", "team-b", "True")]
          : [item("alpha", "team-a", "True"), item("beta", "team-a", "False")],
      };
    }
    return new Response(JSON.stringify(payload), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof fetch;
}

afterEach(() => {
  act(() => {
    selectedNamespace.value = "all";
  });
});

test("renders a row per instance with its columns and links", async () => {
  stubFetch();
  render(<CRDResourceList group="example.io" resource="widgets" />);
  await waitFor(() => body().getByText("alpha"));

  expect(body().getByText("beta")).toBeTruthy();
  expect(body().getAllByText("team-a").length).toBe(2);
  expect(body().getByText("size-alpha")).toBeTruthy();
  expect(body().getByText("Size")).toBeTruthy();
  // The filter button and one status badge each.
  expect(body().getAllByText("Ready").length).toBe(2);
  expect(body().getAllByText("Not ready").length).toBe(2);
  expect(body().getByRole("heading", { name: "Widget" })).toBeTruthy();
  expect(body().queryByText(/Widgets/)).toBeNull();
  expect(body().getByText("2 of 2 shown")).toBeTruthy();
  const link = body().getByText("alpha").closest("a");
  expect(link?.getAttribute("href")).toBe(
    "/extensions/example.io/widgets/team-a/alpha",
  );
  expect(
    calls.some((c) => c.path === "/api/v1/extensions/crds/example.io/widgets"),
  ).toBe(true);
  expect(
    calls.some(
      (c) =>
        c.path === "/api/v1/extensions/resources/example.io/widgets?limit=100",
    ),
  ).toBe(true);
});

test("the search box filters rows by name", async () => {
  stubFetch();
  render(<CRDResourceList group="example.io" resource="widgets" />);
  await waitFor(() => body().getByText("alpha"));

  const input = body().getByPlaceholderText("Search by name…");
  fireEvent.input(input, { target: { value: "alp" } });
  await waitFor(() => expect(body().queryByText("beta")).toBeNull());
  expect(body().getByText("alpha")).toBeTruthy();

  fireEvent.input(input, { target: { value: "zzz" } });
  await waitFor(() => body().getByText("No matching results"));
});

test("refetches with the namespace path when the selected namespace changes", async () => {
  stubFetch();
  render(<CRDResourceList group="example.io" resource="widgets" />);
  await waitFor(() => body().getByText("alpha"));

  act(() => {
    selectedNamespace.value = "team-b";
  });
  await waitFor(() => body().getByText("gamma"));
  expect(body().queryByText("alpha")).toBeNull();
  expect(
    calls.some(
      (c) =>
        c.path ===
        "/api/v1/extensions/resources/example.io/widgets/team-b?limit=100",
    ),
  ).toBe(true);
});

test("confirming a delete sends one DELETE, drops the row and toasts", async () => {
  stubFetch();
  render(<CRDResourceList group="example.io" resource="widgets" />);
  await waitFor(() => body().getByText("alpha"));

  fireEvent.click(body().getByRole("button", { name: "Delete alpha" }));
  body().getByText(/Are you sure you want to delete/);

  const target = within(body().getByRole("dialog")).getByRole("button", {
    name: "Delete",
  });
  // A double click must still send a single request.
  act(() => {
    fireEvent.click(target);
    fireEvent.click(target);
  });

  await waitFor(() => expect(body().queryByText("alpha")).toBeNull());
  const deletes = calls.filter((c) => c.method === "DELETE");
  expect(deletes.length).toBe(1);
  expect(deletes[0].path).toBe(
    "/api/v1/extensions/resources/example.io/widgets/team-a/alpha",
  );
  expect(toasts).toEqual([{ message: "Deleted alpha", type: "success" }]);
  expect(body().queryByText(/Are you sure/)).toBeNull();
});

/** Answer the definition and list requests with the given responses. */
function respond(definition: [unknown, number], list: [unknown, number]) {
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const [payload, status] = String(input).includes("/extensions/crds/")
      ? definition
      : list;
    return new Response(JSON.stringify(payload), {
      status,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof fetch;
}

test("an unknown resource type is not found and offers no create", async () => {
  const missing: [unknown, number] = [{ error: { code: 404 } }, 404];
  respond(missing, missing);
  render(<CRDResourceList group="traefik.io" resource="middlewares" />);
  await waitFor(() => body().getByText("Resource type not found"));
  expect(body().queryByText(/^New /)).toBeNull();
  expect(body().queryByText(/middlewaress/)).toBeNull();
});

test("a forbidden or failed list is not shown as empty", async () => {
  respond([{ data: meta }, 200], [{ error: { code: 403 } }, 403]);
  const view = render(
    <CRDResourceList group="example.io" resource="widgets" />,
  );
  await waitFor(() =>
    body().getByText("You do not have permission to list Widget resources."),
  );
  expect(body().queryByText(/No Widget resources/)).toBeNull();
  view.unmount();

  respond([{ data: meta }, 200], [{ error: { message: "boom" } }, 500]);
  render(<CRDResourceList group="example.io" resource="widgets" />);
  await waitFor(() =>
    body().getByText("Failed to load Widget resources: boom"),
  );
});

test("no Ready condition means no status; date and filter columns resolve", async () => {
  const past = new Date(Date.now() - 3 * 86_400_000).toISOString();
  const col = (name: string, type: string, jsonPath: string) => ({
    name,
    type,
    jsonPath,
  });
  const info = {
    ...meta.info,
    additionalPrinterColumns: [
      col("Since", "date", ".status.since"),
      col("Reason", "string", '.status.conditions[?(@.type == "Ok")].reason'),
      col("Age", "date", ".metadata.creationTimestamp"),
    ],
  };
  const row = {
    ...item("alpha", "team-a", null),
    status: {
      since: past,
      conditions: [{ type: "Ok", status: "True", reason: "Synced" }],
    },
  };
  respond([{ data: { info } }, 200], [{ data: [row] }, 200]);
  render(<CRDResourceList group="example.io" resource="widgets" />);
  await waitFor(() => body().getByText("alpha"));

  expect(body().getByText("3d").getAttribute("title")).toBe(past);
  expect(body().getByText("Synced")).toBeTruthy();
  expect(body().getAllByText("Age").length).toBe(1);
  expect(body().queryByText("Status")).toBeNull();
  expect(body().queryByText("Not ready")).toBeNull();
});
