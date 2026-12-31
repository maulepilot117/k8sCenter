import { afterAll, beforeAll, beforeEach, expect, test } from "bun:test";
import { within } from "@testing-library/react";
import { setAccessToken } from "@/lib/api.ts";
import type { K8sResource } from "@/lib/k8s-types.ts";
import { disconnectWS } from "@/src/lib/ws.ts";
import { hydrate } from "@/src/test-utils/hydrate.tsx";
import {
  act,
  body,
  fireEvent,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

// Bun's own fetch and WebSocket, captured before happy-dom replaces them.
const bunFetch = globalThis.fetch;
const bunWebSocket = globalThis.WebSocket;
const bunRaf = globalThis.requestAnimationFrame;
const bunCancelRaf = globalThis.cancelAnimationFrame;
setupDom({ browser: true });

const { default: ResourceTable } = await import("./ResourceTable.tsx");

function pod(name: string, uid = name): K8sResource {
  return {
    metadata: {
      name,
      uid,
      namespace: "default",
      creationTimestamp: "2026-01-01T00:00:00Z",
    },
    status: { phase: "Running" },
  } as unknown as K8sResource;
}

let requests: Array<{ url: string; method: string }> = [];
let deletes: string[] = [];

function stubList(items: K8sResource[]) {
  requests = [];
  deletes = [];
  // Only the resource list returns the rows; saved views and the rest are empty.
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    requests.push({ url: String(input), method: init?.method ?? "GET" });
    const isList = String(input).includes("/v1/resources/");
    return new Response(
      JSON.stringify({ data: isList ? items : [], metadata: {} }),
      { status: 200, headers: { "Content-Type": "application/json" } },
    );
  }) as unknown as typeof fetch;
}

/** A WebSocket the test drives: it opens, authenticates and delivers events. */
class FakeWebSocket {
  static OPEN = 1;
  static CONNECTING = 0;
  static instances: FakeWebSocket[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: ((e: { data: string }) => void) | null = null;
  onclose: ((e: { code: number }) => void) | null = null;
  onerror: (() => void) | null = null;
  sent: string[] = [];
  constructor(_url: string) {
    FakeWebSocket.instances.push(this);
  }
  send(data: string) {
    this.sent.push(data);
  }
  close() {
    this.readyState = 3;
  }
  receive(msg: unknown) {
    this.onmessage?.({ data: JSON.stringify(msg) });
  }
}

/** requestAnimationFrame the test flushes by hand. */
let frames: Array<() => void> = [];
function flushFrame() {
  const pending = frames;
  frames = [];
  for (const f of pending) f();
}

beforeAll(() => {
  setAccessToken("test-token");
});

beforeEach(() => {
  frames = [];
  FakeWebSocket.instances = [];
  disconnectWS();
});

afterAll(() => {
  for (const s of FakeWebSocket.instances) s.readyState = 3;
  globalThis.fetch = bunFetch;
  globalThis.WebSocket = bunWebSocket;
  globalThis.requestAnimationFrame = bunRaf;
  globalThis.cancelAnimationFrame = bunCancelRaf;
  setAccessToken(null);
});

test("permissions restored before hydration update controls without replacing the table", async () => {
  const { useAuth } = await import("@/lib/auth.ts");
  const { rbac } = useAuth();
  const original = rbac.peek();
  stubList([pod("alpha")]);
  try {
    for (const createHref of [undefined, "/new"]) {
      rbac.value = null;
      const page = await hydrate(
        () => (
          <ResourceTable
            kind="pods"
            title="Pods"
            enableWS={false}
            createHref={createHref}
          />
        ),
        {
          restore: () => {
            rbac.value = { clusterScoped: {}, namespaces: {} };
          },
        },
      );
      try {
        expect(page.errors).toEqual([]);
        const table = within(page.container);
        await waitFor(() => table.getByText("alpha"));
        expect(table.queryByTitle("Actions")).toBeNull();
        expect(table.queryByText("New Pod")).toBeNull();
        await act(async () => {
          rbac.value = {
            clusterScoped: {},
            namespaces: { default: { pods: ["delete", "create"] } },
          };
        });
        table.getByTitle("Actions");
        if (createHref) table.getByText("New Pod");
      } finally {
        page.done();
      }
    }
  } finally {
    rbac.value = original;
  }
});

test("the toolbar count reads N of M match only while a filter narrows the list", async () => {
  stubList([pod("alpha"), pod("beta"), pod("alphabet")]);
  const view = render(
    <ResourceTable kind="pods" title="Pods" enableWS={false} />,
  );
  await waitFor(() => view.getByText("alphabet"));
  // Nothing narrows the list, and the page header carries the count.
  expect(view.queryByTestId("toolbar-count")).toBeNull();

  const search = view.getByPlaceholderText("Search pods...");
  await act(async () => {
    fireEvent.input(search, { target: { value: "alpha" } });
  });
  await waitFor(() =>
    expect(view.getByTestId("toolbar-count").textContent).toBe("2 of 3 match"),
  );

  await act(async () => {
    fireEvent.input(search, { target: { value: "" } });
  });
  await waitFor(() => expect(view.queryByTestId("toolbar-count")).toBeNull());
});

async function mountWithSocket(initial: K8sResource[] = []) {
  globalThis.WebSocket = FakeWebSocket as unknown as typeof WebSocket;
  globalThis.requestAnimationFrame = ((cb: () => void) => {
    frames.push(cb);
    return frames.length;
  }) as unknown as typeof requestAnimationFrame;
  globalThis.cancelAnimationFrame = (() => {}) as typeof cancelAnimationFrame;
  stubList(initial);
  const view = render(<ResourceTable kind="pods" title="Pods" />);
  await waitFor(() =>
    initial.length > 0
      ? view.getByText(initial[0].metadata.name)
      : view.getByText("No pods found"),
  );
  await waitFor(() => expect(FakeWebSocket.instances.length).toBe(1));
  const sock = FakeWebSocket.instances[0];
  await act(async () => {
    sock.readyState = 1;
    sock.onopen?.();
  });
  // The ws store sends auth on open (after reading the token), then waits.
  await waitFor(() =>
    expect(sock.sent.some((m) => m.includes('"type":"auth"'))).toBe(true),
  );
  await act(async () => {
    sock.receive({ type: "auth_ok" });
  });
  await waitFor(() =>
    expect(sock.sent.some((m) => m.includes('"subscribe"'))).toBe(true),
  );
  return { view, sock };
}

function deliver(sock: FakeWebSocket, names: string[]) {
  for (const name of names) {
    sock.receive({
      type: "event",
      id: "pods-all",
      eventType: "ADDED",
      object: pod(name),
    });
  }
}

const names = (from: number, count: number) =>
  Array.from(
    { length: count },
    (_, i) => `burst-${String(from + i).padStart(3, "0")}`,
  );

test("a burst of 50 row updates inside one animation frame all reach the table", async () => {
  const { view, sock } = await mountWithSocket();
  const burst = names(0, 50);
  await act(async () => {
    deliver(sock, burst);
  });
  // Queued for the frame, not applied yet.
  expect(view.queryByText(burst[0])).toBeNull();
  expect(frames.length).toBe(1);

  await act(async () => {
    flushFrame();
  });
  for (const n of burst) view.getByText(n);
  expect(body().queryByText("No pods found")).toBeNull();
});

test("rows from a later frame are added to the rows an earlier frame delivered", async () => {
  const { view, sock } = await mountWithSocket();
  const first = names(0, 5);
  const second = names(5, 5);
  await act(async () => {
    deliver(sock, first);
    flushFrame();
  });
  for (const n of first) view.getByText(n);
  await act(async () => {
    deliver(sock, second);
    flushFrame();
  });
  for (const n of [...first, ...second]) view.getByText(n);
});

function event(eventType: string, object?: K8sResource) {
  return { type: "event", id: "pods-all", eventType, object };
}

test("one frame holding MODIFIED, DELETED and ADDED applies all three", async () => {
  const { view, sock } = await mountWithSocket([
    pod("alpha", "uid-a"),
    pod("beta", "uid-b"),
    pod("gamma", "uid-c"),
  ]);
  await act(async () => {
    sock.receive(event("MODIFIED", pod("alpha-renamed", "uid-a")));
    sock.receive(event("DELETED", pod("beta", "uid-b")));
    sock.receive(event("ADDED", pod("delta", "uid-d")));
  });
  expect(frames.length).toBe(1);
  await act(async () => {
    flushFrame();
  });
  view.getByText("alpha-renamed");
  expect(view.queryByText("alpha")).toBeNull();
  expect(view.queryByText("beta")).toBeNull();
  view.getByText("gamma");
  view.getByText("delta");
});

test("a resync_required message refetches the list instead of applying rows", async () => {
  const { view, sock } = await mountWithSocket([pod("alpha", "uid-a")]);
  const listRequests = () =>
    requests.filter((r) => r.url.includes("/v1/resources/pods")).length;
  const before = listRequests();
  await act(async () => {
    sock.receive(event("ADDED", pod("late", "uid-late")));
    sock.receive({ type: "resync_required", id: "pods-all" });
  });
  await act(async () => {
    flushFrame();
  });
  await waitFor(() => expect(listRequests()).toBe(before + 1));
  // The queued ADDED was dropped with the resync; the refetch owns the rows.
  expect(view.queryByText("late")).toBeNull();
  view.getByText("alpha");
});

test("confirming a row delete twice before the request resolves sends one DELETE", async () => {
  const { view } = await mountWithSocket([pod("alpha", "uid-a")]);
  let release: () => void = () => {};
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  const inner = globalThis.fetch;
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === "DELETE") {
      deletes.push(String(input));
      await gate;
      return new Response(null, { status: 204 });
    }
    return inner(input, init);
  }) as unknown as typeof fetch;

  await act(async () => {
    fireEvent.click(view.getByTitle("Actions"));
  });
  await act(async () => {
    fireEvent.click(view.getByText("Delete"));
  });
  await act(async () => {
    fireEvent.input(view.getByPlaceholderText("alpha"), {
      target: { value: "alpha" },
    });
  });
  const dialog = view.getByRole("dialog");
  const confirm = within(dialog).getByText("Delete");
  // Both clicks land before React renders the loading state.
  await act(async () => {
    fireEvent.click(confirm);
    fireEvent.click(confirm);
  });
  expect(deletes.length).toBe(1);
  expect(deletes[0]).toContain("/alpha?uid=uid-a");
  await act(async () => {
    release();
  });
  expect(deletes.length).toBe(1);
});

test("the row menu follows its row, and closes when the row goes away", async () => {
  const { view, sock } = await mountWithSocket([pod("beta", "uid-b")]);
  const button = view.getByTitle("Actions");
  let bottom = 100;
  const cell = button.parentElement as HTMLElement;
  cell.getBoundingClientRect = () =>
    ({ top: bottom - 20, bottom, right: 400 }) as DOMRect;
  await act(async () => {
    fireEvent.click(button);
  });
  const menu = () =>
    document.querySelector<HTMLElement>("[data-row-menu]") as HTMLElement;
  expect(menu().style.top).toBe("104px");

  bottom = 140;
  await act(async () => {
    sock.receive(event("ADDED", pod("alpha", "uid-a")));
    flushFrame();
  });
  expect(menu().style.top).toBe("144px");

  await act(async () => {
    sock.receive(event("DELETED", pod("beta", "uid-b")));
    flushFrame();
  });
  expect(menu()).toBeNull();
});

test("the row menu closes on Escape and on scroll", async () => {
  const { view } = await mountWithSocket([pod("alpha", "uid-a")]);
  const open = () =>
    act(async () => {
      fireEvent.click(view.getByTitle("Actions"));
    });
  await open();
  view.getByText("Delete");
  await act(async () => {
    fireEvent.keyDown(document, { key: "Escape" });
  });
  expect(view.queryByText("Delete")).toBeNull();
  expect(document.activeElement).toBe(view.getByTitle("Actions"));
  await open();
  view.getByText("Delete");
  await act(async () => {
    fireEvent.scroll(document);
  });
  expect(view.queryByText("Delete")).toBeNull();
});

test("a new watch frame refreshes the age of an unchanged pod", async () => {
  const original = Date.now;
  const start = Date.parse("2026-01-01T00:05:20Z");
  try {
    Date.now = () => start;
    const { view, sock } = await mountWithSocket([
      pod("static"),
      pod("changing"),
    ]);
    view.getAllByText("5m");
    Date.now = () => start + 60000;
    await act(async () => {
      sock.receive(event("MODIFIED", pod("changed", "changing")));
      flushFrame();
    });
    view.getByText("changed");
    expect(view.getAllByText("6m")).toHaveLength(2);
  } finally {
    Date.now = original;
  }
});

test("pod actions in all namespaces track each row's grants after a permission refresh", async () => {
  const { useAuth } = await import("@/lib/auth.ts");
  const { rbac } = useAuth();
  const original = rbac.peek();
  const second = pod("beta");
  second.metadata.namespace = "other";
  try {
    rbac.value = {
      clusterScoped: {},
      namespaces: { default: { pods: ["delete"] } },
    };
    const { view, sock } = await mountWithSocket([pod("alpha"), second]);
    const menu = (name: string) =>
      view
        .getByText(name)
        .closest('[role="row"]')
        ?.querySelector('[title="Actions"]');
    expect(menu("alpha")).toBeTruthy();
    expect(Boolean(menu("beta"))).toBe(false);
    await act(async () => {
      rbac.value = {
        clusterScoped: {},
        namespaces: { other: { pods: ["delete"] } },
      };
    });
    await act(async () => {
      sock.receive(event("ADDED", pod("gamma")));
      flushFrame();
    });
    expect(Boolean(menu("alpha"))).toBe(false);
    expect(menu("beta")).toBeTruthy();
  } finally {
    await act(async () => {
      rbac.value = original;
    });
  }
});

test("a replacement pod with the same name cannot inherit a pending deletion", async () => {
  const { view, sock } = await mountWithSocket([pod("alpha", "original")]);
  await act(async () => {
    fireEvent.click(view.getByTitle("Actions"));
  });
  await act(async () => {
    fireEvent.click(view.getByText("Delete"));
  });
  expect(view.queryByRole("dialog")).toBeTruthy();
  await act(async () => {
    sock.receive(event("DELETED", pod("alpha", "original")));
    sock.receive(event("ADDED", pod("alpha", "replacement")));
    flushFrame();
  });
  expect(Boolean(view.queryByRole("dialog"))).toBe(false);
  expect(deletes.length).toBe(0);
});

test("pod list and subscription opt into table rows together", async () => {
  const { sock } = await mountWithSocket([pod("alpha")]);
  expect(requests.some((r) => r.url.includes("table=pod-v1"))).toBe(true);
  expect(
    sock.sent.map((s) => JSON.parse(s)).find((s) => s.type === "subscribe"),
  ).toMatchObject({ kind: "pods", projection: "pod-v1" });
});

test("a large window keeps focus, row positions, and the complete filtered set", async () => {
  const rows = names(0, 500).map((n) => pod(n));
  const { view } = await mountWithSocket(rows);
  const table = view.getByRole("table");
  expect(table.getAttribute("aria-rowcount")).toBe("501");
  const first = view
    .getByText("burst-000")
    .closest('[role="row"]')
    ?.querySelector("button") as HTMLButtonElement;
  await act(async () => first.focus());
  await act(async () => {
    table.scrollTop = 500 * 48;
    fireEvent.scroll(table);
  });
  expect(document.activeElement).toBe(first);
  expect(
    view
      .getByText("burst-499")
      .closest('[role="row"]')
      ?.getAttribute("aria-rowindex"),
  ).toBe("501");
  expect(table.querySelectorAll('[role="row"]').length).toBeLessThan(60);
  await act(async () => {
    fireEvent.input(view.getByPlaceholderText("Search pods..."), {
      target: { value: "burst-200" },
    });
  });
  expect(view.getByText("burst-200")).toBeTruthy();
  expect(table.getAttribute("aria-rowcount")).toBeNull();
});

test("watch denial clears queued rows and an older in-flight reload cannot restore them", async () => {
  const { view, sock } = await mountWithSocket([pod("gone")]);
  const pending = Promise.withResolvers<Response>();
  let signal: AbortSignal | undefined;
  globalThis.fetch = ((_url: string, init: RequestInit) => {
    signal = init.signal as AbortSignal;
    return pending.promise;
  }) as unknown as typeof fetch;
  await act(async () => {
    fireEvent.click(view.getByLabelText("Refresh"));
  });
  await act(async () => {
    deliver(sock, ["queued"]);
    sock.receive({ type: "error", id: "pods-all", code: 403 });
    flushFrame();
  });
  expect(signal?.aborted).toBe(true);
  await act(async () => {
    pending.resolve(
      new Response(
        JSON.stringify({ data: [pod("later")], metadata: { continue: "bad" } }),
        { headers: { "Content-Type": "application/json" } },
      ),
    );
    deliver(sock, ["late-watch"]);
    flushFrame();
  });
  expect(view.queryByText("Load more")).toBeNull();
  expect(view.queryByTitle("Actions")).toBeNull();
  expect(view.queryByText("queued")).toBeNull();
  expect(view.queryByText("gone")).toBeNull();
  expect(view.queryByText("later")).toBeNull();
  expect(view.queryByText("late-watch")).toBeNull();
});
test("denied continuation drops earlier rows, menus and the old cursor", async () => {
  globalThis.fetch = (async (url: string) => {
    if (!url.includes("/resources/"))
      return new Response(JSON.stringify({ data: [] }), {
        headers: { "Content-Type": "application/json" },
      });
    const page = url.includes("continue=");
    const metadata = { continue: "old" };
    const body = page
      ? { error: { message: "Denied", code: 403 } }
      : { data: [pod("gone")], metadata };
    return new Response(JSON.stringify(body), {
      status: page ? 403 : 200,
      headers: { "Content-Type": "application/json" },
    });
  }) as unknown as typeof fetch;
  const view = render(
    <ResourceTable kind="pods" title="Pods" enableWS={false} />,
  );
  await waitFor(() => view.getByText("gone"));
  await act(async () => {
    fireEvent.click(view.getByText("Load more"));
  });
  await waitFor(() => expect(view.queryByText("gone")).toBeNull());
  expect(view.queryByTitle("Actions")).toBeNull();
  expect(view.queryByText("Load more")).toBeNull();
});

test("sparse remote pages remain pageable and a capped list warns instead of reporting no resources", async () => {
  const { switchCluster, currentTarget } = await import("@/lib/cluster.ts");
  const original = currentTarget();
  const urls: string[] = [];
  switchCluster("remote", "generation");
  try {
    globalThis.fetch = (async (url: string) => {
      const resource = url.includes("/resources/");
      if (resource) urls.push(url);
      const metadata = !resource
        ? {}
        : url.includes("continue=")
          ? { truncated: true }
          : { continue: "opaque/+" };
      return new Response(JSON.stringify({ data: [], metadata }), {
        headers: { "Content-Type": "application/json" },
      });
    }) as unknown as typeof fetch;
    const view = render(<ResourceTable kind="pods" title="Pods" />);
    await waitFor(() => view.getByText("Load more"));
    expect(view.queryByText("No pods found")).toBeNull();
    expect(urls[0]).toContain("paging=native-v1");
    await act(async () => {
      fireEvent.click(view.getByText("Load more"));
    });
    await waitFor(() => view.getByText(/list limit/));
    expect(urls[1]).toContain("continue=opaque%2F%2B");
    expect(view.queryByText("No pods found")).toBeNull();
    view.unmount();
  } finally {
    switchCluster(original.clusterId, original.generation);
  }
});

test("rapid mixed-case searches pick up a replaced row with the same UID", async () => {
  const { view, sock } = await mountWithSocket(
    names(0, 300).map((n) => pod(n)),
  );
  const search = view.getByPlaceholderText("Search pods...");
  await act(async () => {
    fireEvent.input(search, { target: { value: "DeFaUlt" } });
  });
  await waitFor(() => view.getByText("burst-000"));
  await act(async () => {
    fireEvent.input(search, { target: { value: "NE" } });
    sock.receive(event("MODIFIED", pod("New-Name", "burst-000")));
    flushFrame();
    fireEvent.input(search, { target: { value: " nEW-N " } });
  });
  await waitFor(() => view.getByText("New-Name"));
  expect(view.queryByText("burst-000")).toBeNull();
  expect(view.getByTestId("toolbar-count").textContent).toBe("1 of 300 match");
});
