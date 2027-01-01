import { afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import type {
  RubrikNamespaceDetail,
  RubrikNamespaceList,
  RubrikObject,
  RubrikStatus,
} from "@/lib/rubrik-types.ts";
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
 * The Velero dashboard loads status, backups, restores, schedules and
 * locations together. It explains a missing Velero, lists the tab's items
 * with a search box, opens the matching wizard, refreshes on demand, and
 * deletes a backup or schedule after a typed confirmation (reloading after).
 * The overview adds counts, a health donut and a read-only assurance strip.
 */
const bunFetch = globalThis.fetch;
const bunWebSocket = globalThis.WebSocket;
const bunAlert = globalThis.alert;
setupDom({ browser: true });

const { default: VeleroDashboard } = await import("./VeleroDashboard.tsx");
const { clusterEpoch } = await import("@/src/lib/cluster.ts");
const { resetRubrikStatusForTest } = await import("@/src/lib/rubrik-status.ts");

class QuietWebSocket {
  static readonly OPEN = 1;
  readyState = 0;
  send() {}
  close() {}
  addEventListener() {}
  removeEventListener() {}
}

interface Call {
  method: string;
  url: string;
}
let calls: Call[] = [];
let alerts: string[] = [];

const backup = (name: string, extra: Record<string, unknown> = {}) => ({
  name,
  namespace: "velero",
  phase: "Completed",
  snapshotVolumes: true,
  itemsBackedUp: 5,
  totalItems: 5,
  warnings: 0,
  errors: 0,
  startTime: "2026-01-01T00:00:00Z",
  ...extra,
});
const restore = (name: string, backupName: string) => ({
  name,
  namespace: "velero",
  phase: "Completed",
  backupName,
  itemsRestored: 1,
  totalItems: 1,
  warnings: 0,
  errors: 0,
});
const schedule = (name: string) => ({
  name,
  namespace: "velero",
  phase: "Enabled",
  schedule: "0 2 * * *",
  paused: false,
});

interface Api {
  detected?: boolean;
  backups?: unknown[];
  restores?: unknown[];
  schedules?: unknown[];
  failList?: boolean;
  /** Lists answered as denied: an empty list with metadata.accessDenied. */
  denied?: Array<"backups" | "restores" | "schedules">;
  deleteStatus?: number;
  /** GET /v1/clusters, for a link notice to name a cluster. */
  clusters?: unknown[];
  assurance?: { status: number; body?: unknown };
  /** Rubrik's answers; absent means the provider is off (every path 404). */
  rubrik?: {
    status: unknown;
    list?: RubrikNamespaceList;
    /** The list read fails with this status and reason. */
    listFail?: { status: number; reason: string };
    detail?: RubrikNamespaceDetail;
    slaDomains?: unknown;
    restores?: unknown;
  };
}
let api: Api = {};

function fail(status: number, reason?: string) {
  return new Response(
    JSON.stringify({ error: { code: status, message: "x", reason } }),
    { status, headers: { "Content-Type": "application/json" } },
  );
}

beforeEach(() => {
  calls = [];
  alerts = [];
  api = { detected: true };
  resetRubrikStatusForTest();
  globalThis.WebSocket = QuietWebSocket as unknown as typeof WebSocket;
  globalThis.alert = ((m: string) => {
    alerts.push(m);
  }) as typeof alert;
  setAccessToken("t");
  window.history.replaceState(null, "", "/");
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = String(input);
    const method = init?.method ?? "GET";
    calls.push({ method, url });
    if (method === "DELETE") {
      if (api.deleteStatus) return fail(api.deleteStatus);
      return new Response(null, { status: 204 });
    }
    if (url.includes("/velero/assurance/status")) {
      const a = api.assurance ?? { status: 500 };
      return a.status === 200 ? json(a.body) : fail(a.status);
    }
    if (url.endsWith("/v1/clusters")) {
      return api.clusters ? json(api.clusters) : fail(500);
    }
    if (url.includes("/v1/rubrik/")) {
      const r = api.rubrik;
      if (!r) return fail(404);
      if (url.endsWith("/rubrik/status")) return json(r.status);
      if (url.endsWith("/rubrik/namespaces")) {
        return r.listFail
          ? fail(r.listFail.status, r.listFail.reason)
          : json(r.list);
      }
      if (url.endsWith("/rubrik/operations?kind=restore")) {
        return r.restores ? json(r.restores) : fail(500);
      }
      if (url.endsWith("/rubrik/sla-domains")) {
        return r.slaDomains ? json(r.slaDomains) : fail(500);
      }
      if (/\/rubrik\/namespaces\/[^/]+$/.test(url) && r.detail) {
        return json(r.detail);
      }
      return fail(404);
    }
    if (api.failList) return fail(500);
    if (url.endsWith("/velero/status")) {
      return json({
        detected: api.detected ?? true,
        bslCount: 1,
        vslCount: 0,
        lastChecked: "2026-01-01T00:00:00Z",
      });
    }
    for (const list of api.denied ?? []) {
      if (url.endsWith(`/velero/${list}`)) {
        return new Response(
          JSON.stringify({
            data: [],
            metadata: { total: 0, accessDenied: true },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
    }
    if (url.endsWith("/velero/backups")) return json(api.backups ?? []);
    if (url.endsWith("/velero/restores")) return json(api.restores ?? []);
    if (url.endsWith("/velero/schedules")) return json(api.schedules ?? []);
    if (url.endsWith("/velero/locations")) {
      return json({
        backupStorageLocations: [
          {
            name: "default-bsl",
            namespace: "velero",
            provider: "aws",
            bucket: "b",
            phase: "Available",
            default: true,
          },
        ],
        volumeSnapshotLocations: [],
      });
    }
    return json({});
  }) as unknown as typeof globalThis.fetch;
});
afterEach(() => {
  // Drop the quiet socket from the shared ws store; left in CONNECTING, it
  // stops a later test file's subscription from opening its own socket.
  disconnectWS();
  globalThis.fetch = bunFetch;
  globalThis.WebSocket = bunWebSocket;
  globalThis.alert = bunAlert;
  setAccessToken(null);
  window.history.replaceState(null, "", "/");
  resetRubrikStatusForTest();
});

const listCalls = () =>
  calls.filter((c) => c.method === "GET" && c.url.includes("/v1/velero/"));

test("loads all five resources and lists backups with a count", async () => {
  api.backups = [backup("nightly-1"), backup("nightly-2", { errors: 2 })];
  const view = render(<VeleroDashboard initialTab="backups" />);
  expect(view.container.textContent).toContain("Loading…");
  await settle();
  const urls = listCalls().map((c) => c.url);
  for (const part of [
    "status",
    "backups",
    "restores",
    "schedules",
    "locations",
  ]) {
    expect(urls.some((u) => u.endsWith(`/v1/velero/${part}`))).toBe(true);
  }
  const text = view.container.textContent ?? "";
  expect(view.container.querySelector("h1")?.textContent).toBe("Backups");
  expect(text).toContain("2 backups");
  expect(text).toContain("nightly-1");
  expect(text).toContain("nightly-2");
  expect(text).toContain("2 errors");
});

test("a single item is not pluralised", async () => {
  api.backups = [backup("only")];
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(view.container.textContent).toContain("1 backup");
  expect(view.container.textContent).not.toContain("1 backups");
});

test("explains that Velero is not installed", async () => {
  api.detected = false;
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(view.container.textContent).toContain("Velero not detected");
  expect(view.container.querySelector("input")).toBeNull();
  expect(body().queryByRole("button", { name: /New backup/ })).not.toBeNull();
});

test("shows an error when the data cannot be loaded", async () => {
  api.failList = true;
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(view.container.textContent).toContain("Failed to load Velero data");
  // A failed read is not a count of zero.
  expect(view.container.textContent).not.toContain("0 backups");
  expect(view.container.querySelector("input")).toBeNull();
});

test("the search box narrows backups by name or schedule", async () => {
  api.backups = [
    backup("alpha"),
    backup("beta", { scheduleName: "weekly" }),
    backup("gamma"),
  ];
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const input = view.container.querySelector("input") as HTMLInputElement;
  await act(async () => {
    fireEvent.change(input, { target: { value: "WEEK" } });
  });
  expect(view.container.textContent).toContain("beta");
  expect(view.container.textContent).not.toContain("alpha");
  expect(view.container.textContent).not.toContain("gamma");
  await act(async () => {
    fireEvent.change(input, { target: { value: "" } });
  });
  expect(view.container.textContent).toContain("alpha");
});

test("restores and schedules tabs list their items and search them", async () => {
  api.restores = [restore("r-1", "b-a"), restore("r-2", "b-b")];
  api.schedules = [schedule("daily"), schedule("hourly")];
  const restores = render(<VeleroDashboard initialTab="restores" />);
  await settle();
  expect(restores.container.querySelector("h1")?.textContent).toBe("Restores");
  expect(restores.container.textContent).toContain("2 restores");
  const input = restores.container.querySelector("input") as HTMLInputElement;
  await act(async () => {
    fireEvent.change(input, { target: { value: "b-b" } });
  });
  expect(restores.container.textContent).toContain("r-2");
  expect(restores.container.textContent).not.toContain("r-1");
  restores.unmount();

  const schedules = render(<VeleroDashboard initialTab="schedules" />);
  await settle();
  expect(schedules.container.querySelector("h1")?.textContent).toBe(
    "Schedules",
  );
  expect(schedules.container.textContent).toContain("2 schedules");
  const sInput = schedules.container.querySelector("input") as HTMLInputElement;
  await act(async () => {
    fireEvent.change(sInput, { target: { value: "hour" } });
  });
  expect(schedules.container.textContent).toContain("hourly");
  expect(schedules.container.textContent).not.toContain("daily");
});

test("each tab's create button opens its own wizard", async () => {
  api.backups = [backup("a")];
  for (const [tab, label, title] of [
    ["backups", "New backup", "Create Backup"],
    ["restores", "New restore", "Create Restore"],
    ["schedules", "New schedule", "Create Schedule"],
  ] as const) {
    const view = render(<VeleroDashboard initialTab={tab} />);
    await settle();
    expect(document.body.textContent).not.toContain(title);
    await act(async () => {
      fireEvent.click(body().getByRole("button", { name: new RegExp(label) }));
    });
    expect(document.body.textContent).toContain(title);
    view.unmount();
  }
});

test("?action=create opens the wizard for the tab", async () => {
  window.history.replaceState(null, "", "/backup/schedules?action=create");
  render(<VeleroDashboard initialTab="schedules" />);
  await settle();
  expect(document.body.textContent).toContain("Create Schedule");
});

test("Refresh reloads the data", async () => {
  api.backups = [backup("a")];
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const before = listCalls().length;
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  });
  await settle();
  expect(listCalls().length).toBe(before * 2);
  body().getByRole("button", { name: "Refresh" });
});

/** The row's Delete button, then the dialog's typed confirmation. */
async function clickDelete() {
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Delete" }));
  });
}
async function confirmDelete(name: string, kind: "backup" | "schedule") {
  const dialog = body().getByRole("dialog");
  const button = body().getByRole("button", {
    name: `Delete ${kind}`,
  }) as HTMLButtonElement;
  expect(button.disabled).toBe(true);
  await act(async () => {
    fireEvent.change(dialog.querySelector("input") as HTMLInputElement, {
      target: { value: name },
    });
  });
  await act(async () => {
    fireEvent.click(button);
  });
  await settle();
}

test("deleting a backup asks first, then sends DELETE and reloads", async () => {
  api.backups = [backup("nightly-1")];
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const before = listCalls().length;

  await clickDelete();
  expect(body().getByRole("dialog").textContent).toContain(
    'Velero deletes the backup "nightly-1", its files in the backup storage location',
  );
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Cancel" }));
  });
  await settle();
  expect(body().queryByRole("dialog")).toBeNull();
  expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(0);

  await clickDelete();
  expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(0);
  await confirmDelete("nightly-1", "backup");
  const deletes = calls.filter((c) => c.method === "DELETE");
  expect(deletes).toHaveLength(1);
  expect(deletes[0]?.url).toContain("/v1/velero/backups/velero/nightly-1");
  expect(listCalls().length).toBe(before * 2);
  expect(alerts).toEqual([]);
});

test("a failed backup delete says so on the page and leaves the button usable", async () => {
  api.backups = [backup("nightly-1")];
  api.deleteStatus = 500;
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  await clickDelete();
  await confirmDelete("nightly-1", "backup");
  expect(alerts).toEqual([]);
  expect(
    body().getByText(/Could not delete the backup "nightly-1"/),
  ).toBeTruthy();
  expect(body().getByRole("button", { name: "Delete" })).toBeTruthy();
});

test("deleting a schedule asks first, then sends DELETE and reloads", async () => {
  api.schedules = [schedule("daily")];
  render(<VeleroDashboard initialTab="schedules" />);
  await settle();
  await clickDelete();
  expect(body().getByRole("dialog").textContent).toContain(
    "Backups it has already made stay in storage.",
  );
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Cancel" }));
  });
  expect(calls.filter((c) => c.method === "DELETE")).toHaveLength(0);

  await clickDelete();
  await confirmDelete("daily", "schedule");
  const deletes = calls.filter((c) => c.method === "DELETE");
  expect(deletes).toHaveLength(1);
  expect(deletes[0]?.url).toContain("/v1/velero/schedules/velero/daily");
});

test("the overview shows counts, backup health, recent backups and locations", async () => {
  api.backups = [
    backup("ok-1"),
    backup("bad-1", { phase: "Failed" }),
    backup("ok-2"),
  ];
  api.restores = [restore("r-1", "ok-1")];
  api.schedules = [schedule("daily"), schedule("hourly")];
  api.assurance = {
    status: 200,
    body: {
      enabled: true,
      collection: "ok",
      collectionSource: "this_replica",
      policyCount: 1,
      open: { total: 1, byCondition: {} },
    },
  };
  const view = render(<VeleroDashboard initialTab="overview" />);
  await settle();
  await settle();
  const text = view.container.textContent ?? "";
  expect(view.container.querySelector("h1")?.textContent).toBe(
    "Backup and restore",
  );
  expect(text).toContain("Backup health");
  expect(text).toContain("Completed");
  expect(text).toContain("Recent backups");
  expect(text).toContain("ok-1");
  expect(text).toContain("Backup storage locations");
  expect(text).toContain("default-bsl");
  expect(
    view.container.querySelector('input[placeholder="Search…"]'),
  ).toBeNull();
  expect(
    view.container.querySelector('[data-testid="velero-assurance-open-count"]')
      ?.textContent,
  ).toBe("1 open exception");
});

test("a partially failed backup is counted apart from failed ones", async () => {
  api.backups = [
    backup("part", { phase: "PartiallyFailed" }),
    backup("bad", { phase: "Failed" }),
  ];
  const view = render(<VeleroDashboard initialTab="overview" />);
  await settle();
  const text = view.container.textContent ?? "";
  expect(text).toContain("Failed1Partially failed1");
});

test("the health chart names each backup in exactly one category", async () => {
  api.backups = [
    backup("complete"),
    backup("failed", { phase: "Failed" }),
    backup("partial", { phase: "PartiallyFailed" }),
    backup("new", { phase: "New" }),
    backup("progress", { phase: "InProgress" }),
    backup("unknown", { phase: "Unknown" }),
  ];
  const view = render(<VeleroDashboard initialTab="overview" />);
  await settle();
  const chart = view.container.querySelector('[data-chart="donut"]');
  expect(chart?.getAttribute("aria-label")).toBe(
    "Completed: 1, Failed: 1, Partially failed: 1, In progress: 2, Other: 1",
  );
});

test("a cluster switch drops a delete waiting to be confirmed", async () => {
  api.backups = [backup("nightly-1")];
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  await clickDelete();
  body().getByRole("dialog");
  await act(async () => {
    clusterEpoch.value = clusterEpoch.peek() + 1;
  });
  expect(body().queryByRole("dialog")).toBeNull();
});

test("the assurance strip hides on 501 and shows a state word on 403", async () => {
  api.assurance = { status: 501 };
  const hidden = render(<VeleroDashboard initialTab="overview" />);
  await settle();
  await settle();
  expect(
    hidden.container.querySelector('[data-testid="velero-assurance-strip"]'),
  ).toBeNull();
  hidden.unmount();

  api.assurance = { status: 403 };
  const forbidden = render(<VeleroDashboard initialTab="overview" />);
  await settle();
  await settle();
  const state = forbidden.container.querySelector(
    '[data-testid="velero-assurance-state"]',
  );
  expect(state?.getAttribute("data-state")).toBe("forbidden");
  expect(state?.textContent).toBe(
    "You do not have permission to view backup exceptions.",
  );
  expect(
    forbidden.container.querySelector(
      '[data-testid="velero-assurance-honesty"]',
    ),
  ).not.toBeNull();
});

test("a tab whose list is denied says so instead of showing an empty table", async () => {
  api.denied = ["backups"];
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(body().getByTestId("velero-denied-note").textContent).toBe(
    "You may not list Velero backups on this cluster.",
  );
  expect(view.container.textContent).not.toContain("0 backups");
  expect(view.container.textContent).toContain("Not visible to you");
  expect(view.container.querySelector("input[type=search], input")).toBeNull();
});

test("the overview names every denied list, so a zero count is not read as none", async () => {
  api.denied = ["backups", "schedules"];
  api.restores = [restore("r1", "b1")];
  const view = render(<VeleroDashboard initialTab="overview" />);
  await settle();
  expect(body().getByTestId("velero-denied-note").textContent).toBe(
    "You may not list Velero backups and schedules on this cluster, so the counts below leave them out.",
  );
  // No tile or donut claims a zero for a denied list.
  const tiles = (href: string) =>
    view.container.querySelectorAll(`a[href="${href}"]`).length;
  expect(tiles("/backup/backups")).toBe(0);
  expect(tiles("/backup/schedules")).toBe(0);
  expect(tiles("/backup/restores")).toBe(1);
  expect(body().getByTestId("velero-health-denied").textContent).toContain(
    "Not visible to you",
  );
  expect(view.container.querySelector('[aria-label="No backups"]')).toBeNull();
});

test("a list that becomes readable on Refresh drops its denial note", async () => {
  api.denied = ["backups"];
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  body().getByTestId("velero-denied-note");
  api.denied = [];
  api.backups = [backup("now-visible")];
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  });
  await settle();
  expect(body().queryByTestId("velero-denied-note")).toBeNull();
  expect(view.container.textContent).toContain("now-visible");
  expect(view.container.textContent).toContain("1 backup");
});

test("a permitted empty list shows no denial note", async () => {
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(body().queryByTestId("velero-denied-note")).toBeNull();
});

// ---------------------------------------------------------------------------
// Rubrik objects on the Backups page

function rubrikStatusOf(
  state = "mapped",
  over: Partial<RubrikStatus> = {},
): RubrikStatus {
  return {
    enabled: true,
    preview: true,
    writesEnabled: false,
    cluster: { id: "local", state: state as RubrikStatus["cluster"]["state"] },
    ...over,
  };
}

function rubrikObject(over: Partial<RubrikObject> = {}): RubrikObject {
  return {
    family: "namespace",
    id: "obj-shop",
    name: "shop",
    coverage: { namespaces: ["shop"] },
    configuredSla: { id: "sla-gold", name: "Gold" },
    effectiveSla: { id: "sla-gold", name: "Gold" },
    compliance: "in_compliance",
    newestSnapshot: "2026-01-01T00:00:00Z",
    mayHoldClusterScoped: false,
    canSnapshot: false,
    canChangeSla: false,
    canRestore: false,
    ...over,
  };
}

function rubrikListOf(objects: RubrikObject[] = [rubrikObject()]) {
  return {
    noAccess: false,
    namespaces: objects.map((o) => ({
      namespace: o.name,
      protected: true,
      compliance: o.compliance,
      objectIds: [o.id],
      actionTargets: [o.id],
      canSnapshot: false,
      canChangeSla: false,
      canRestore: false,
    })),
    objects,
    freshness: { fetchedAt: new Date().toISOString(), stale: false },
  } satisfies RubrikNamespaceList;
}

const rubrikReads = () =>
  calls.filter(
    (c) => c.method === "GET" && c.url.endsWith("/rubrik/namespaces"),
  ).length;

test("Rubrik objects are listed with the Velero backups, a provider each", async () => {
  api.backups = [backup("nightly-1")];
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const text = view.container.textContent ?? "";
  expect(text).toContain("1 backup · 1 Rubrik object");
  expect(text).toContain("nightly-1");
  expect(text).toContain("SLA Gold");
  expect(text).toContain("In compliance");
  const providers = body()
    .getAllByRole("row")
    .slice(1)
    .map(
      (r: HTMLElement) => r.querySelectorAll('[role="cell"]')[1]?.textContent,
    );
  expect(providers).toEqual(["Velero", "Rubrik"]);
});

test("Rubrik rows show on a cluster without Velero", async () => {
  api.detected = false;
  // Whatever the backups endpoint says, Velero is not there to list.
  api.backups = [backup("ghost")];
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(view.container.textContent).toContain("Velero not detected");
  expect(view.container.textContent).toContain("SLA Gold");
  expect(view.container.textContent).not.toContain("ghost");
  expect(view.container.querySelector("input")).not.toBeNull();
});

test("Rubrik rows show when Velero's backups are denied, and no Velero row does", async () => {
  api.backups = [backup("hidden")];
  api.denied = ["backups"];
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  body().getByTestId("velero-denied-note");
  expect(view.container.textContent).toContain("SLA Gold");
  expect(view.container.textContent).not.toContain("hidden");
});

test("the search box narrows Rubrik rows by name or SLA", async () => {
  api.rubrik = {
    status: rubrikStatusOf(),
    list: rubrikListOf([
      rubrikObject(),
      rubrikObject({
        id: "obj-cart",
        name: "cart",
        effectiveSla: { id: "sla-silver", name: "Silver" },
      }),
    ]),
  };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const input = view.container.querySelector("input") as HTMLInputElement;
  await act(async () => {
    fireEvent.change(input, { target: { value: "SILVER" } });
  });
  const text = view.container.textContent ?? "";
  expect(text).toContain("cart");
  expect(text).not.toContain("SLA Gold");
});

test("Snapshots opens the Rubrik detail; closing it re-reads the rows in place", async () => {
  const object = rubrikObject();
  const list = rubrikListOf([object]);
  api.rubrik = {
    status: rubrikStatusOf(),
    list,
    detail: {
      namespace: list.namespaces[0],
      objects: [
        {
          ...object,
          snapshots: [{ id: "s-1", time: "2026-01-01T00:00:00Z" }],
          jobs: [],
        },
      ],
      freshness: { fetchedAt: new Date().toISOString(), stale: false },
    },
  };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(rubrikReads()).toBe(1);
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Snapshots of shop" }));
  });
  await settle();
  expect(calls.some((c) => c.url.endsWith("/v1/rubrik/namespaces/shop"))).toBe(
    true,
  );
  const panel = body().getByRole("dialog", { name: "Rubrik details for shop" });
  expect(panel.textContent).toContain("Available");
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Close" }));
  });
  await settle();
  expect(body().queryByRole("dialog")).toBeNull();
  expect(rubrikReads()).toBe(2);
  expect(view.container.textContent).toContain("SLA Gold");
});

/** Opens shop's Rubrik panel on the Backups tab, then closes it. */
async function openAndCloseShopPanel(failReread: {
  status: number;
  reason: string;
}) {
  const object = rubrikObject();
  const list = rubrikListOf([object]);
  api.rubrik = {
    status: rubrikStatusOf(),
    list,
    detail: {
      namespace: list.namespaces[0],
      objects: [{ ...object, snapshots: [], jobs: [] }],
      freshness: { fetchedAt: new Date().toISOString(), stale: false },
    },
  };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Snapshots of shop" }));
  });
  await settle();
  if (api.rubrik) api.rubrik.listFail = failReread;
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Close" }));
  });
  await settle();
  expect(rubrikReads()).toBe(2);
  return view;
}

test("a failed re-read after the panel closes keeps the rows, marked out of date", async () => {
  const view = await openAndCloseShopPanel({
    status: 503,
    reason: "access_check_failed",
  });
  const text = view.container.textContent ?? "";
  expect(text).toContain("SLA Gold");
  body().getByRole("button", { name: "Snapshots of shop" });
  expect(text).toContain(
    "Rubrik: k8sCenter could not refresh the Rubrik data. The Rubrik rows show what RSC last returned, fetched",
  );
  // k8sCenter's own failure is not blamed on RSC.
  expect(text).not.toContain("RSC could not");
  expect(text).not.toContain("The Rubrik data could not be loaded.");
});

test("a re-read refused as not set up replaces the rows", async () => {
  const view = await openAndCloseShopPanel({
    status: 409,
    reason: "not_mapped",
  });
  const text = view.container.textContent ?? "";
  expect(text).toContain("Rubrik is not set up for this cluster.");
  expect(
    body().queryByRole("button", { name: "Snapshots of shop" }),
  ).toBeNull();
});

test("an RSC failure says so above the backups", async () => {
  api.backups = [backup("nightly-1")];
  api.rubrik = {
    status: rubrikStatusOf(),
    listFail: { status: 503, reason: "unreachable" },
  };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(view.container.textContent).toContain(
    "Rubrik: RSC could not be reached",
  );
  expect(view.container.textContent).toContain("nightly-1");
});

test("an unset-up cluster says so, with the setup link for admins", async () => {
  api.rubrik = { status: rubrikStatusOf("not_configured") };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(view.container.textContent).toContain(
    "Rubrik is not set up for this cluster.",
  );
  expect(
    body().getByRole("link", { name: "Set up Rubrik" }).getAttribute("href"),
  ).toBe("/settings/general#rubrik");
});

test("a status without the cluster's state reads as Rubrik not loaded", async () => {
  api.rubrik = {
    status: { enabled: true, preview: true, writesEnabled: false },
  };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(view.container.textContent).toContain(
    "The Rubrik data could not be loaded.",
  );
});

test("with Rubrik off the Backups page shows no Rubrik row or note", async () => {
  api.backups = [backup("nightly-1")];
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(view.container.textContent).not.toContain("Rubrik");
  expect(view.container.textContent).toContain("1 backup");
});

test("a user with no Rubrik read access is told how access is granted", async () => {
  api.backups = [backup("nightly-1")];
  api.rubrik = {
    status: rubrikStatusOf(),
    list: { ...rubrikListOf(), noAccess: true },
  };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const text = view.container.textContent ?? "";
  expect(text).toContain("you do not have Rubrik read access");
  expect(text).toContain("rubrik.kubecenter.io");
  expect(body().queryByRole("button", { name: /^Snapshots of/ })).toBeNull();
  expect(text).toContain("nightly-1");
});

test("a stale list keeps its rows and says what failed and when it was fetched", async () => {
  const list = rubrikListOf();
  api.rubrik = {
    status: rubrikStatusOf(),
    list: {
      ...list,
      freshness: {
        fetchedAt: new Date(Date.now() - 2 * 3_600_000).toISOString(),
        stale: true,
        error: "auth_failed",
      },
    },
  };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const text = view.container.textContent ?? "";
  expect(text).toContain("Rubrik: RSC refused k8sCenter's credentials");
  expect(text).toContain("fetched 2h ago");
  body().getByRole("button", { name: "Snapshots of shop" });
});

test("k8sCenter's own failure is not blamed on RSC", async () => {
  api.rubrik = {
    status: rubrikStatusOf(),
    listFail: { status: 503, reason: "access_check_failed" },
  };
  const view = render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const text = view.container.textContent ?? "";
  expect(text).toContain("The Rubrik data could not be loaded.");
  expect(text).not.toContain("RSC");
});

test("Refresh after an unreadable setup reads the setup again, then lists Rubrik", async () => {
  api.rubrik = { status: rubrikStatusOf("unavailable"), list: rubrikListOf() };
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(rubrikReads()).toBe(0);
  const statusReads = () =>
    calls.filter((c) => c.url.endsWith("/rubrik/status")).length;
  const before = statusReads();
  api.rubrik = { ...api.rubrik, status: rubrikStatusOf() };
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  });
  await settle();
  await settle();
  expect(statusReads()).toBe(before + 1);
  expect(rubrikReads()).toBe(1);
  body().getByRole("button", { name: "Snapshots of shop" });
});

test("Refresh reads Rubrik again too", async () => {
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(rubrikReads()).toBe(1);
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Refresh" }));
  });
  await settle();
  expect(rubrikReads()).toBe(2);
});

// ---------------------------------------------------------------------------
// Rubrik SLA domains on the Schedules page

test("Rubrik objects are listed with the Velero schedules, with how often their SLA runs", async () => {
  api.schedules = [schedule("daily")];
  api.rubrik = {
    status: rubrikStatusOf(),
    list: rubrikListOf([rubrikObject({ slaAssignment: "Direct" })]),
    slaDomains: {
      noAccess: false,
      slaDomains: [{ id: "sla-gold", name: "Gold", frequency: 4 * 3.6e12 }],
    },
  };
  const view = render(<VeleroDashboard initialTab="schedules" />);
  await settle();
  const text = view.container.textContent ?? "";
  expect(text).toContain("1 schedule · 1 Rubrik object");
  expect(text).toContain("daily");
  expect(text).toContain("SLA Gold");
  expect(text).toContain("every 4 h");
  const providers = body()
    .getAllByRole("row")
    .slice(1)
    .map(
      (r: HTMLElement) => r.querySelectorAll('[role="cell"]')[1]?.textContent,
    );
  expect(providers).toEqual(["Velero", "Rubrik"]);
});

test("a failed SLA domain read only leaves the frequency out", async () => {
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  const view = render(<VeleroDashboard initialTab="schedules" />);
  await settle();
  expect(view.container.textContent).toContain("SLA Gold");
  expect(view.container.textContent).not.toContain("every");
});

test("Rubrik SLA rows show on a cluster without Velero, and Details opens the panel", async () => {
  api.detected = false;
  api.schedules = [schedule("ghost")];
  const object = rubrikObject();
  const list = rubrikListOf([object]);
  api.rubrik = {
    status: rubrikStatusOf(),
    list,
    detail: {
      namespace: list.namespaces[0],
      objects: [{ ...object, snapshots: [], jobs: [] }],
      freshness: { fetchedAt: new Date().toISOString(), stale: false },
    },
  };
  const view = render(<VeleroDashboard initialTab="schedules" />);
  await settle();
  expect(view.container.textContent).toContain("Velero not detected");
  expect(view.container.textContent).toContain("SLA Gold");
  expect(view.container.textContent).not.toContain("ghost");
  await act(async () => {
    fireEvent.click(
      body().getByRole("button", { name: "Rubrik details of shop" }),
    );
  });
  await settle();
  body().getByRole("dialog", { name: "Rubrik details for shop" });
});

test("the SLA domains are read only on the Schedules tab", async () => {
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(calls.some((c) => c.url.endsWith("/rubrik/sla-domains"))).toBe(false);
});

test("the Restores tab lists Rubrik restores, not Rubrik objects", async () => {
  api.restores = [restore("r1", "nightly-1")];
  api.rubrik = {
    status: rubrikStatusOf(),
    list: rubrikListOf(),
    restores: {
      operations: [
        {
          id: "op-1",
          kind: "restore",
          clusterId: "local",
          namespace: "shop",
          objectId: "obj-shop",
          state: "failed",
          message: "quota exceeded",
          createdAt: "2026-01-01T00:00:00Z",
          updatedAt: "2026-01-01T00:00:00Z",
        },
      ],
    },
  };
  const view = render(<VeleroDashboard initialTab="restores" />);
  await settle();
  const text = view.container.textContent ?? "";
  expect(text).toContain("1 restore · 1 Rubrik restore");
  expect(text).toContain("r1");
  expect(text).toContain("quota exceeded");
  expect(text).not.toContain("SLA Gold");
  const providers = body()
    .getAllByRole("row")
    .slice(1)
    .map(
      (r: HTMLElement) => r.querySelectorAll('[role="cell"]')[1]?.textContent,
    );
  expect(providers).toEqual(["Velero", "Rubrik"]);
});

test("Rubrik restores show on a cluster without Velero", async () => {
  api.detected = false;
  api.restores = [restore("ghost", "b")];
  api.rubrik = {
    status: rubrikStatusOf(),
    // The restored object is no longer in the list: its restore still shows.
    list: rubrikListOf([]),
    restores: {
      operations: [
        {
          id: "op-1",
          kind: "restore",
          clusterId: "local",
          namespace: "shop",
          objectId: "obj-shop",
          state: "running",
          createdAt: "2026-01-01T00:00:00Z",
          updatedAt: "2026-01-01T00:00:00Z",
        },
      ],
      truncated: true,
    },
  };
  const view = render(<VeleroDashboard initialTab="restores" />);
  await settle();
  const text = view.container.textContent ?? "";
  expect(text).toContain("Velero not detected");
  expect(text).toContain("Running");
  expect(text).not.toContain("ghost");
  expect(text).toContain("Showing the most recent Rubrik restores");
});

test("a failed Rubrik restore listing says so and keeps the Velero restores", async () => {
  api.restores = [restore("r1", "nightly-1")];
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  const view = render(<VeleroDashboard initialTab="restores" />);
  await settle();
  expect(view.container.textContent).toContain(
    "The Rubrik restores could not be loaded.",
  );
  expect(view.container.textContent).toContain("r1");
});

test("the Rubrik restores are read only on the Restores tab", async () => {
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  expect(calls.some((c) => c.url.includes("/rubrik/operations"))).toBe(false);
});

// ---------------------------------------------------------------------------
// New restore: Velero backup or Rubrik snapshot

/** A Rubrik list where team-a's object may be restored. */
function restorableList() {
  const list: RubrikNamespaceList = rubrikListOf([
    rubrikObject({ canRestore: true }),
  ]);
  list.namespaces[0].canRestore = true;
  return list;
}

async function openNewRestore() {
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: /New restore/ }));
  });
  await settle();
}

test("with a Rubrik namespace to restore, New Restore asks where to restore from", async () => {
  api.backups = [backup("a")];
  const list = restorableList();
  api.rubrik = {
    status: rubrikStatusOf("mapped", { writesEnabled: true }),
    list,
    detail: {
      namespace: list.namespaces[0],
      objects: [{ ...list.objects[0], snapshots: [], jobs: [] }],
      freshness: { fetchedAt: new Date().toISOString(), stale: false },
    },
  };
  render(<VeleroDashboard initialTab="restores" />);
  await settle();
  await openNewRestore();
  const dialog = body().getByRole("dialog", { name: "New restore" });
  expect(document.body.textContent).not.toContain("Create Restore");
  // Velero is installed, so it is the default.
  expect(
    (dialog.querySelector('input[value="velero"]') as HTMLInputElement).checked,
  ).toBe(true);
  await act(async () => {
    fireEvent.click(dialog.querySelector('input[value="rubrik"]') as Element);
  });
  expect((dialog.querySelector("select") as HTMLSelectElement).value).toBe(
    "shop",
  );
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Continue" }));
  });
  await settle();
  expect(body().queryByRole("dialog", { name: "New restore" })).toBeNull();
  body().getByRole("dialog", { name: "Rubrik details for shop" });
});

test("choosing a Velero backup opens the Velero restore wizard", async () => {
  api.backups = [backup("a")];
  api.rubrik = {
    status: rubrikStatusOf("mapped", { writesEnabled: true }),
    list: restorableList(),
  };
  render(<VeleroDashboard initialTab="restores" />);
  await settle();
  await openNewRestore();
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Continue" }));
  });
  expect(document.body.textContent).toContain("Create Restore");
});

test("without Velero the Rubrik snapshot is the only choice", async () => {
  api.detected = false;
  api.rubrik = {
    status: rubrikStatusOf("mapped", { writesEnabled: true }),
    list: restorableList(),
  };
  render(<VeleroDashboard initialTab="restores" />);
  await settle();
  await openNewRestore();
  const dialog = body().getByRole("dialog", { name: "New restore" });
  const velero = dialog.querySelector(
    'input[value="velero"]',
  ) as HTMLInputElement;
  expect(velero.disabled).toBe(true);
  expect(
    (dialog.querySelector('input[value="rubrik"]') as HTMLInputElement).checked,
  ).toBe(true);
  expect(dialog.textContent).toContain("Velero is not installed here");
});

test("without a Rubrik namespace to restore, New Restore opens the Velero wizard", async () => {
  api.backups = [backup("a")];
  // Rubrik is readable, but the server allows no restore here.
  api.rubrik = { status: rubrikStatusOf(), list: rubrikListOf() };
  render(<VeleroDashboard initialTab="restores" />);
  await settle();
  await openNewRestore();
  expect(body().queryByRole("dialog", { name: "New restore" })).toBeNull();
  expect(document.body.textContent).toContain("Create Restore");
});

// ---------------------------------------------------------------------------
// Rubrik notification links: /backup/backups?namespace=&cluster=

const { LOCAL_CLUSTER_ID, LOCAL_GENERATION, switchCluster } = await import(
  "@/src/lib/cluster.ts"
);

const NOT_LISTED = "is not in your Rubrik list";
const OTHER_CLUSTER = "This link is about";
const panelFor = (ns: string) =>
  body().queryByRole("dialog", { name: `Rubrik details for ${ns}` });

/** The Rubrik answers for a list with shop, whose details can be read. */
function linkedRubrik() {
  const object = rubrikObject();
  const list = rubrikListOf([object]);
  return {
    status: rubrikStatusOf(),
    list,
    detail: {
      namespace: list.namespaces[0],
      objects: [{ ...object, snapshots: [], jobs: [] }],
      freshness: { fetchedAt: new Date().toISOString(), stale: false },
    },
  };
}

/** Renders the Backups page as the link's URL would, then lets it load. */
async function openLink(props: {
  linkNamespace?: string;
  linkCluster?: string;
}) {
  const q = new URLSearchParams();
  if (props.linkNamespace) q.set("namespace", props.linkNamespace);
  if (props.linkCluster) q.set("cluster", props.linkCluster);
  window.history.replaceState(null, "", `/backup/backups?${q}`);
  const view = render(<VeleroDashboard initialTab="backups" {...props} />);
  await settle();
  await settle();
  return view;
}

afterEach(() => {
  switchCluster(LOCAL_CLUSTER_ID, LOCAL_GENERATION);
});

test("a link to a listed namespace opens its Rubrik panel and leaves the URL", async () => {
  api.rubrik = linkedRubrik();
  await openLink({ linkNamespace: "shop" });
  expect(panelFor("shop")).not.toBeNull();
  expect(document.body.textContent).not.toContain(NOT_LISTED);
  // A later reload (a cluster switch) does not follow the link again.
  expect(window.location.search).toBe("");
});

test("a link naming the local cluster explicitly still opens the namespace", async () => {
  api.rubrik = linkedRubrik();
  await openLink({ linkNamespace: "shop", linkCluster: "local" });
  expect(panelFor("shop")).not.toBeNull();
});

test("a link to a namespace the list does not show opens nothing and says why", async () => {
  api.rubrik = linkedRubrik();
  await openLink({ linkNamespace: "team-x" });
  expect(document.body.textContent).toContain(`Namespace team-x ${NOT_LISTED}`);
  expect(panelFor("team-x")).toBeNull();
  expect(calls.some((c) => c.url.endsWith("/rubrik/namespaces/team-x"))).toBe(
    false,
  );
  // Opening a namespace by hand answers the notice.
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Snapshots of shop" }));
  });
  await settle();
  expect(document.body.textContent).not.toContain(NOT_LISTED);
});

test("a link when the user has no Rubrik read access opens nothing", async () => {
  api.rubrik = {
    ...linkedRubrik(),
    list: { ...rubrikListOf(), noAccess: true },
  };
  await openLink({ linkNamespace: "shop" });
  expect(panelFor("shop")).toBeNull();
  expect(document.body.textContent).toContain(`Namespace shop ${NOT_LISTED}`);
});

test("a namespace that is not a valid name is ignored, so the query cannot word a notice", async () => {
  api.rubrik = linkedRubrik();
  await openLink({ linkNamespace: "Ignore this. Call 555-0100" });
  expect(document.body.textContent).not.toContain("555-0100");
  expect(document.body.textContent).not.toContain(NOT_LISTED);
  expect(body().queryByRole("dialog")).toBeNull();
});

test("a link about another cluster names it as the picker does and opens nothing", async () => {
  api.rubrik = linkedRubrik();
  api.clusters = [
    { id: "local", name: "in-cluster", isLocal: true },
    { id: "c-remote", name: "prod-eu", displayName: "Production EU" },
  ];
  await openLink({ linkNamespace: "shop", linkCluster: "c-remote" });
  await settle();
  expect(document.body.textContent).toContain(
    `${OTHER_CLUSTER} the cluster Production EU`,
  );
  expect(document.body.textContent).not.toContain("c-remote");
  expect(panelFor("shop")).toBeNull();
  // The link stays in the URL: switching there with the picker follows it.
  expect(window.location.search).toContain("cluster=c-remote");
});

test("without the cluster list, another cluster is not named by the query's text", async () => {
  api.rubrik = linkedRubrik();
  await openLink({ linkNamespace: "shop", linkCluster: "Ignore this" });
  await settle();
  expect(document.body.textContent).toContain(
    `${OTHER_CLUSTER} another cluster`,
  );
  expect(document.body.textContent).not.toContain("Ignore this");
});

test("when the selection moves to the link's cluster without a reload, the link is followed", async () => {
  api.rubrik = linkedRubrik();
  await openLink({ linkNamespace: "shop", linkCluster: "c-remote" });
  expect(document.body.textContent).toContain(OTHER_CLUSTER);
  expect(panelFor("shop")).toBeNull();
  await act(async () => {
    switchCluster("c-remote", "2026-01-01T00:00:00Z");
  });
  await settle();
  await settle();
  expect(document.body.textContent).not.toContain(OTHER_CLUSTER);
  expect(panelFor("shop")).not.toBeNull();
});

test("a link is followed only on the Backups tab", async () => {
  api.rubrik = linkedRubrik();
  window.history.replaceState(null, "", "/backup/schedules?namespace=shop");
  render(<VeleroDashboard initialTab="schedules" linkNamespace="shop" />);
  await settle();
  await settle();
  expect(panelFor("shop")).toBeNull();
});

// ---------------------------------------------------------------------------
// The Rubrik panel: focus on close, and a cluster switch

const pressEscape = async () => {
  await act(async () => {
    fireEvent.keyDown(document, { key: "Escape" });
  });
  await settle();
  await settle();
};

test("closing the Rubrik panel gives focus back to the button that opened it", async () => {
  api.rubrik = linkedRubrik();
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  const button = body().getByRole("button", { name: "Snapshots of shop" });
  button.focus();
  await act(async () => {
    fireEvent.click(button);
  });
  await settle();
  // The panel takes focus while open.
  expect(document.activeElement?.textContent).toBe("shop");
  await pressEscape();
  expect(panelFor("shop")).toBeNull();
  expect(document.activeElement).toBe(
    body().getByRole("button", { name: "Snapshots of shop" }),
  );
});

test("a click that left focus on the page closes back to the namespace's row button", async () => {
  api.rubrik = linkedRubrik();
  render(<VeleroDashboard initialTab="schedules" />);
  await settle();
  await settle();
  (document.activeElement as HTMLElement | null)?.blur();
  await act(async () => {
    fireEvent.click(
      body().getByRole("button", { name: "Rubrik details of shop" }),
    );
  });
  await settle();
  expect(panelFor("shop")).not.toBeNull();
  await pressEscape();
  expect(document.activeElement).toBe(
    body().getByRole("button", { name: "Rubrik details of shop" }),
  );
});

test("a link's panel closes back to its namespace's row and is not reopened", async () => {
  api.rubrik = linkedRubrik();
  await openLink({ linkNamespace: "shop" });
  expect(panelFor("shop")).not.toBeNull();
  await pressEscape();
  expect(panelFor("shop")).toBeNull();
  expect(document.activeElement).toBe(
    body().getByRole("button", { name: "Snapshots of shop" }),
  );
});

test("a cluster switch closes the Rubrik panel", async () => {
  api.rubrik = linkedRubrik();
  render(<VeleroDashboard initialTab="backups" />);
  await settle();
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Snapshots of shop" }));
  });
  await settle();
  expect(panelFor("shop")).not.toBeNull();
  await act(async () => {
    switchCluster("c-remote", "2026-01-01T00:00:00Z");
  });
  await settle();
  expect(panelFor("shop")).toBeNull();
});
