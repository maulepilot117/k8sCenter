import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import { fetchCurrentUser, logout } from "@/lib/auth.ts";
import type { AppNotification } from "@/lib/notif-center-types.ts";
import { disconnectWS } from "@/src/lib/ws.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

/**
 * The notification feed lists the page the server returns, refetches when a
 * filter or the page changes (a filter returns to the first page), keeps only
 * the newest response, marks an unread row read on click, and refetches
 * after a live "notifications" event with the filters as they are then.
 */
const bunFetch = globalThis.fetch;
const bunWebSocket = globalThis.WebSocket;
setupDom({ browser: true });

const { default: NotificationFeed } = await import("./NotificationFeed.tsx");

interface Call {
  method: string;
  url: string;
  keepalive?: boolean;
}
let calls: Call[] = [];
let total = 60;
let feedFails = false;
/** Per-request hook so a test can hold a list request. */
let hold: (url: URL) => Promise<Response> | null = () => null;

/** A socket that never connects; the test pushes events into the latest one. */
class FakeSocket {
  static readonly OPEN = 1;
  static instances: FakeSocket[] = [];
  onopen: unknown = null;
  onmessage: ((e: { data: string }) => void) | null = null;
  onclose: unknown = null;
  onerror: unknown = null;
  readyState = 0;
  constructor() {
    FakeSocket.instances.push(this);
  }
  send() {}
  close() {}
}

const note = (i: number, over: Record<string, unknown> = {}) => ({
  id: `n-${i}`,
  source: "alert",
  severity: "critical",
  title: `Notification ${String(i).padStart(2, "0")}`,
  message: "m",
  createdAt: "2026-11-05T00:00:00Z",
  ...over,
});

function page(url: URL) {
  const offset = Number(url.searchParams.get("offset") ?? 0);
  const limit = Number(url.searchParams.get("limit") ?? 25);
  const n = Math.max(0, Math.min(limit, total - offset));
  return Array.from({ length: n }, (_, i) => note(offset + i));
}

function stubApi() {
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = new URL(String(input), "http://localhost/");
    calls.push({
      method: init?.method ?? "GET",
      url: `${url.pathname}${url.search}`,
      keepalive: init?.keepalive,
    });
    if (
      url.pathname === "/api/v1/notifications" &&
      (init?.method ?? "GET") === "GET"
    ) {
      const held = hold(url);
      if (held) return held;
      if (feedFails) return new Response("{}", { status: 500 });
      return new Response(
        JSON.stringify({ data: page(url), metadata: { total } }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    }
    return json({});
  }) as unknown as typeof globalThis.fetch;
}

beforeEach(() => {
  calls = [];
  total = 60;
  feedFails = false;
  hold = () => null;
  FakeSocket.instances = [];
  globalThis.WebSocket = FakeSocket as unknown as typeof WebSocket;
  setAccessToken("t");
  stubApi();
});
afterEach(async () => {
  globalThis.fetch = (async () =>
    json({})) as unknown as typeof globalThis.fetch;
  await act(async () => {
    await logout();
  });
  disconnectWS();
  globalThis.fetch = bunFetch;
  globalThis.WebSocket = bunWebSocket;
  setAccessToken(null);
});
afterAll(() => {
  disconnectWS();
});

/** A ResourceTable's body rows: every row after the header. */
const dataRows = (root: ParentNode) =>
  [...root.querySelectorAll('[role="table"] [role="row"]')].slice(
    1,
  ) as HTMLElement[];
const cellsOf = (row: ParentNode) =>
  row.querySelectorAll<HTMLElement>('[role="cell"]');

async function mount() {
  const view = render(<NotificationFeed />);
  await settle();
  return view.container as HTMLElement;
}

const lists = () =>
  calls.filter((c) => c.method === "GET" && c.url.startsWith("/api/v1/notif"));
const lastList = () => new URL(lists().at(-1)?.url ?? "", "http://localhost/");
const titles = (root: HTMLElement) =>
  dataRows(root).map((r) => cellsOf(r)[2].textContent);

test("cursor pages refetch on back and discard anchors on filter changes", async () => {
  hold = (url) => {
    const cursor = url.searchParams.get("cursor");
    expect(url.searchParams.has("offset")).toBe(false);
    return Promise.resolve(
      new Response(
        JSON.stringify({
          data: [note(cursor === "start" ? 1 : 2)],
          metadata: { continue: cursor === "start" ? "tied+id" : "" },
        }),
        { headers: { "Content-Type": "application/json" } },
      ),
    );
  };
  const root = await mount();
  const click = async (name: string) => {
    await act(async () => {
      fireEvent.click(body().getByRole("button", { name }));
    });
    await settle();
  };
  await click("Next");
  expect(lastList().searchParams.get("cursor")).toBe("tied+id");
  expect(titles(root)[0]).toBe("Notification 02");
  await click("Previous");
  expect(lastList().searchParams.get("cursor")).toBe("start");
  await click("Next");
  await choose("Status", "unread");
  expect(lastList().searchParams.get("cursor")).toBe("start");
  expect(lastList().searchParams.get("read")).toBe("unread");
  hold = () => null;
  await click("Show exact total");
  expect(lastList().searchParams.get("offset")).toBe("0");
  expect(root.textContent).toContain("of 60");
});

const choose = async (label: string, value: string) => {
  const select = [...document.querySelectorAll("label")]
    .find((l) => l.firstChild?.textContent === label)
    ?.querySelector("select") as Element;
  await act(async () => {
    fireEvent.change(select, { target: { value } });
  });
  await settle();
};

test("shows the first page with its range and total", async () => {
  const root = await mount();
  expect(titles(root)).toHaveLength(25);
  expect(titles(root)[0]).toBe("Notification 00");
  expect(root.textContent).toContain("Showing 1-25 of 60");
  const url = lastList();
  expect(url.searchParams.get("limit")).toBe("25");
  expect(url.searchParams.get("cursor")).toBe("start");
  expect(url.searchParams.has("offset")).toBe(false);
  expect(url.searchParams.has("source")).toBe(false);
});

test("an empty feed says there are no notifications", async () => {
  total = 0;
  const root = await mount();
  expect(root.textContent).toContain("No notifications yet");
});

test("a failed fetch says so instead of the empty state, and Retry reloads", async () => {
  feedFails = true;
  const root = await mount();
  expect(root.textContent).toContain("Could not load notifications.");
  expect(root.textContent).not.toContain("No notifications yet");
  feedFails = false;
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Retry" }));
  });
  await settle();
  expect(titles(root)).toHaveLength(25);
});

test("a single page has a count and no pager; a filtered empty feed says so", async () => {
  total = 3;
  const root = await mount();
  expect(root.textContent).toContain("Showing 1-3 of 3");
  expect(body().queryByRole("button", { name: "Next" })).toBeNull();
  total = 0;
  await choose("Severity", "info");
  expect(root.textContent).toContain("No notifications match these filters");
});

test("Next and Previous move by one page and stop at both ends", async () => {
  const root = await mount();
  const prev = body().getByRole("button", {
    name: "Previous",
  }) as HTMLButtonElement;
  expect(prev.disabled).toBe(true);
  const next = () =>
    body().getByRole("button", { name: "Next" }) as HTMLButtonElement;
  await act(async () => {
    fireEvent.click(next());
  });
  await settle();
  expect(lastList().searchParams.get("offset")).toBe("25");
  expect(titles(root)[0]).toBe("Notification 25");
  await act(async () => {
    fireEvent.click(next());
  });
  await settle();
  expect(root.textContent).toContain("Showing 51-60 of 60");
  expect(next().disabled).toBe(true);
  await act(async () => {
    fireEvent.click(
      body().getByRole("button", { name: "Previous" }) as HTMLButtonElement,
    );
  });
  await settle();
  expect(titles(root)[0]).toBe("Notification 25");
});

test("changing a filter sends it and returns to the first page", async () => {
  const root = await mount();
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Next" }));
  });
  await settle();
  expect(lastList().searchParams.get("offset")).toBe("25");

  await choose("Severity", "warning");
  expect(lastList().searchParams.get("severity")).toBe("warning");
  expect(lastList().searchParams.get("offset")).toBe("0");
  expect(titles(root)[0]).toBe("Notification 00");

  await choose("Status", "unread");
  expect(lastList().searchParams.get("read")).toBe("unread");
  expect(lastList().searchParams.get("severity")).toBe("warning");

  await choose("Source", "policy");
  expect(lastList().searchParams.get("source")).toBe("policy");

  await choose("Source", "all");
  expect(lastList().searchParams.has("source")).toBe(false);
});

test("a slow response for an older filter does not replace the newer list", async () => {
  const release: Array<(r: Response) => void> = [];
  hold = (url) =>
    url.searchParams.get("severity") === "info"
      ? new Promise<Response>((resolve) => {
          release.push(resolve);
        })
      : null;
  const root = await mount();
  await choose("Severity", "info");
  await choose("Severity", "critical");
  expect(titles(root)[0]).toBe("Notification 00");
  await act(async () => {
    release[0](
      new Response(
        JSON.stringify({
          data: [note(99, { title: "Stale one" })],
          metadata: { total: 1 },
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    await new Promise((r) => setTimeout(r, 0));
  });
  expect(root.textContent).not.toContain("Stale one");
  expect(root.textContent).toContain("Showing 1-25 of 60");
});

test("clicking an unread row marks it read at once and sends one keepalive request", async () => {
  // A cluster notification has no link for a non-admin, so no navigation.
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = new URL(String(input), "http://localhost/");
    calls.push({
      method: init?.method ?? "GET",
      url: `${url.pathname}${url.search}`,
      keepalive: init?.keepalive,
    });
    if ((init?.method ?? "GET") === "GET") {
      return new Response(
        JSON.stringify({
          data: [
            note(1, { source: "cluster", title: "Unread one" }),
            note(2, { source: "cluster", title: "Read one", read: true }),
          ],
          metadata: { total: 2 },
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    }
    return json({});
  }) as unknown as typeof globalThis.fetch;
  const root = await mount();
  const cell = (text: string) =>
    [...root.querySelectorAll<HTMLElement>('[role="cell"]')].find(
      (td) => td.textContent === text,
    ) as HTMLElement;
  const bold = (text: string) =>
    cell(text).firstElementChild?.className.includes("font-medium");
  expect(bold("Unread one")).toBe(true);
  expect(bold("Read one")).toBe(false);

  await act(async () => {
    fireEvent.click(cell("Read one"));
  });
  expect(calls.filter((c) => c.method === "POST")).toHaveLength(0);

  await act(async () => {
    fireEvent.click(cell("Unread one"));
  });
  const posts = calls.filter((c) => c.method === "POST");
  expect(posts).toHaveLength(1);
  expect(posts[0].url).toBe("/api/v1/notifications/n-1/read");
  expect(posts[0].keepalive).toBe(true);
  expect(bold("Unread one")).toBe(false);

  await act(async () => {
    fireEvent.click(cell("Unread one"));
  });
  expect(calls.filter((c) => c.method === "POST")).toHaveLength(1);
});

test("admin-only destinations link for an admin and not for a viewer", async () => {
  // Match the synthetic /auth/me response across the bootstrap render.
  const identity = { sub: "u1", provider: "local", sid: "feed-test" };
  setAccessToken(
    `fixture.${btoa(JSON.stringify(identity)).replaceAll("=", "")}.fixture`,
  );
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    if (url.includes("/auth/me") || url.includes("/auth/")) {
      return json({
        user: {
          id: "u1",
          username: "u",
          provider: "local",
          kubernetesUsername: "u",
          kubernetesGroups: [],
          roles: ["admin"],
        },
        rbac: {},
      });
    }
    return new Response(
      JSON.stringify({
        data: [note(1, { source: "cluster", title: "Cluster event" })],
        metadata: { total: 1 },
      }),
      { status: 200, headers: { "Content-Type": "application/json" } },
    );
  }) as unknown as typeof globalThis.fetch;
  const root = await mount();
  const titleCell = () =>
    [...root.querySelectorAll<HTMLElement>('[role="cell"]')].find(
      (td) => td.textContent === "Cluster event",
    ) as HTMLElement;
  expect(titleCell().querySelector("a")).toBeNull();

  await act(async () => {
    await fetchCurrentUser();
  });
  expect(titleCell().querySelector("a")?.getAttribute("href")).toBe(
    "/settings/clusters",
  );
});

test("a live notifications event refetches after the debounce with the current filters", async () => {
  const root = await mount();
  await choose("Severity", "warning");
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Next" }));
  });
  await settle();
  const before = lists().length;
  expect(lastList().searchParams.get("offset")).toBe("25");

  const sock = FakeSocket.instances.at(-1) as FakeSocket;
  await act(async () => {
    sock.onmessage?.({
      data: JSON.stringify({
        type: "event",
        id: "notif-feed",
        eventType: "ADDED",
        object: {},
      }),
    });
  });
  expect(lists()).toHaveLength(before);
  await act(async () => {
    await new Promise((r) => setTimeout(r, 2100));
  });
  expect(lists()).toHaveLength(before + 1);
  expect(lastList().searchParams.get("severity")).toBe("warning");
  expect(lastList().searchParams.get("offset")).toBe("25");
  expect(titles(root)[0]).toBe("Notification 25");
});

// ---------------------------------------------------------------------------
// Rubrik (U16)

const asNote = (o: Record<string, unknown>) => o as unknown as AppNotification;

const GAP_MESSAGE =
  "Rubrik monitoring was down from 2026-11-01T00:00:00Z until 2026-11-03T00:00:00Z (about 48 hours); failures before 2026-11-02T00:00:00Z were not raised individually.";

/** The Rubrik rows the stub returns; replaced by a test to change the feed. */
let rubrikRows: Array<Record<string, unknown>> = [];

const rubrikDefaults = () => [
  note(1, {
    source: "rubrik",
    severity: "warning",
    title: "Rubrik snapshot failed",
    message: "A Rubrik snapshot job failed.",
    resourceKind: "RubrikProtection",
    resourceNamespace: "team-a",
    resourceUid: "ev-1",
  }),
  note(2, {
    source: "rubrik",
    severity: "warning",
    title: "Rubrik snapshot failed",
    message: "A Rubrik snapshot job failed.",
    resourceNamespace: "team-b",
    clusterId: "c-remote",
    resourceUid: "ev-2",
  }),
  note(3, {
    source: "rubrik",
    severity: "warning",
    title: "Rubrik monitoring gap",
    message: GAP_MESSAGE,
    clusterId: "local",
  }),
  note(4, { title: "Other", resourceNamespace: "team-a", message: "alert m" }),
];

/** A feed that returns rubrikRows for every list. */
function stubRubrikFeed() {
  rubrikRows = rubrikDefaults();
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = new URL(String(input), "http://localhost/");
    calls.push({
      method: init?.method ?? "GET",
      url: `${url.pathname}${url.search}`,
      keepalive: init?.keepalive,
    });
    if (url.pathname === "/api/v1/notifications") {
      return new Response(
        JSON.stringify({
          data: rubrikRows,
          metadata: { total: rubrikRows.length },
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    }
    return json({});
  }) as unknown as typeof globalThis.fetch;
}

/** Each row's title-cell context line, or null when it has none. */
const contexts = (root: HTMLElement) =>
  dataRows(root).map(
    (r) =>
      cellsOf(r)[2].querySelector('[data-testid="notif-context"]')
        ?.textContent ?? null,
  );

test("a Rubrik row names its source and links to the Rubrik page", async () => {
  stubRubrikFeed();
  const root = await mount();
  const row = dataRows(root)[0];
  const cells = cellsOf(row);
  expect(cells[1].textContent).toBe("Rubrik");
  // The title is drawn as a link: the row has a destination for any reader.
  expect(cells[2].querySelector("a")?.textContent).toBe(
    "Rubrik snapshot failed",
  );
  expect(row.style.cursor).toBe("pointer");
  const { notifActionUrl } = await import("@/lib/notif-action.ts");
  // A row about a namespace opens it; a remote cluster is named so the page
  // does not show the selected cluster's data as the row's; a local row with
  // no namespace (a monitoring gap) opens the page itself.
  const expected = [
    "/backup/backups?namespace=team-a",
    "/backup/backups?namespace=team-b&cluster=c-remote",
    "/backup/backups",
  ];
  for (const isAdmin of [false, true]) {
    const urls = rubrikDefaults()
      .filter((n) => n.source === "rubrik")
      .map((n) => notifActionUrl(asNote(n), { isAdmin }));
    expect(urls).toEqual(expected);
  }
  // Namespace names are query-encoded.
  expect(
    notifActionUrl(
      asNote(note(5, { source: "rubrik", resourceNamespace: "a&b" })),
    ),
  ).toBe("/backup/backups?namespace=a%26b");
});

test("an account security alert is labelled Account and links to the account page", async () => {
  const { notifActionUrl } = await import("@/lib/notif-action.ts");
  const { NOTIF_SOURCES, NOTIF_SOURCE_CATEGORIES, SOURCE_LABELS } =
    await import("@/lib/notif-center-types.ts");
  const alert = asNote(note(7, { source: "security" }));
  for (const isAdmin of [false, true]) {
    expect(notifActionUrl(alert, { isAdmin })).toBe("/account");
  }
  expect(SOURCE_LABELS.security).toBe("Account");
  // The feed can filter on it; a rule cannot name it (never dispatched).
  expect(NOTIF_SOURCES).toContain("security");
  expect(NOTIF_SOURCE_CATEGORIES.flatMap((c) => c.sources)).not.toContain(
    "security",
  );
});

test("Rubrik rows with the same fixed title say which namespace, cluster and gap they are about", async () => {
  stubRubrikFeed();
  const root = await mount();
  expect(contexts(root)).toEqual([
    "Namespace team-a. A Rubrik snapshot job failed.",
    "Namespace team-b, cluster c-remote. A Rubrik snapshot job failed.",
    // R24: the gap's length and cutoff are in the message; the local
    // cluster is not named.
    GAP_MESSAGE,
    // Other sources are unchanged.
    null,
  ]);
});

test("the Source filter offers Rubrik and sends source=rubrik", async () => {
  stubRubrikFeed();
  await mount();
  const options = [...document.querySelectorAll("label")]
    .find((l) => l.firstChild?.textContent === "Source")
    ?.querySelectorAll("option");
  expect([...(options ?? [])].map((o) => o.textContent)).toContain("Rubrik");
  await choose("Source", "rubrik");
  expect(lastList().searchParams.get("source")).toBe("rubrik");
});

test("an id-only Rubrik frame refetches, and the new row comes from the feed", async () => {
  stubRubrikFeed();
  const root = await mount();
  const before = lists().length;
  // The server's answer changes; the frame itself carries none of it.
  rubrikRows = [
    note(9, {
      source: "rubrik",
      severity: "critical",
      title: "Rubrik connection failing",
      message: "k8sCenter could not read from Rubrik Security Cloud.",
    }),
  ];
  const sock = FakeSocket.instances.at(-1) as FakeSocket;
  // KTD11: a Rubrik row's live frame is its id alone, no source or title.
  await act(async () => {
    sock.onmessage?.({
      data: JSON.stringify({
        type: "event",
        id: "notif-feed",
        eventType: "ADDED",
        object: { id: "n-9" },
      }),
    });
  });
  await act(async () => {
    await new Promise((r) => setTimeout(r, 2100));
  });
  expect(lists()).toHaveLength(before + 1);
  const row = dataRows(root);
  expect(row).toHaveLength(1);
  expect(cellsOf(row[0])[2].querySelector("a")?.textContent).toBe(
    "Rubrik connection failing",
  );
  expect(contexts(root)).toEqual([
    "k8sCenter could not read from Rubrik Security Cloud.",
  ]);
});

test("a Helm alert opens its release, naming a remote cluster", async () => {
  const { notifActionUrl } = await import("@/lib/notif-action.ts");
  const helm = (o: Record<string, unknown>) =>
    notifActionUrl(
      asNote(
        note(8, {
          source: "helm",
          resourceNamespace: "team-a",
          resourceName: "web",
          ...o,
        }),
      ),
    );
  expect(helm({})).toBe("/helm/team-a/web");
  expect(helm({ clusterId: "local" })).toBe("/helm/team-a/web");
  expect(helm({ clusterId: "c-remote" })).toBe(
    "/helm/team-a/web?cluster=c-remote",
  );
});

test("every notification link leads to a page this build serves", async () => {
  const { notifActionUrl } = await import("@/lib/notif-action.ts");
  const pages = `${import.meta.dir}/../pages`;
  for (const source of [
    "alert",
    "policy",
    "gitops",
    "diagnostic",
    "scan",
    "cluster",
    "audit",
    "limits",
    "velero",
    "certmanager",
    "external_secrets",
    "helm",
    "rubrik",
    "security",
  ]) {
    const url = notifActionUrl(
      asNote(
        note(1, {
          source,
          resourceNamespace: undefined,
          resourceName: undefined,
        }),
      ),
      { isAdmin: true },
    );
    const found = await Promise.all(
      [`${pages}${url}.astro`, `${pages}${url}/index.astro`].map((f) =>
        Bun.file(f).exists(),
      ),
    );
    expect([source, url, found.includes(true)]).toEqual([source, url, true]);
  }
});

test("a smaller exact total returns the feed to a populated page", async () => {
  const root = await mount();
  total = 2;
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Next" }));
  });
  await settle();
  expect(lastList().searchParams.get("offset")).toBe("0");
  expect(titles(root)).toHaveLength(2);
  expect(root.textContent).toContain("Showing 1-2 of 2");
});
