import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import {
  act,
  body,
  fireEvent,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

// Bun's own fetch, captured before happy-dom replaces it.
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: UserWizard } = await import("./UserWizard.tsx");
const { default: VeleroBackupWizard } = await import(
  "./VeleroBackupWizard.tsx"
);
const { default: VeleroRestoreWizard } = await import(
  "./VeleroRestoreWizard.tsx"
);
const { default: VeleroScheduleWizard } = await import(
  "./VeleroScheduleWizard.tsx"
);

interface Call {
  url: string;
  method: string;
  body: Record<string, unknown> | null;
}

let calls: Call[] = [];
/** What /v1/velero/status answers; a test may replace it before render. */
let veleroStatus: Record<string, unknown> = {};
/** When set, /v1/velero/status waits for this before answering. */
let statusGate: Promise<void> | null = null;
/** When true, /v1/velero/status answers 500. */
let statusFails = false;

/** A gate a test opens by hand, to make the status answer arrive late. */
function gate(): { promise: Promise<void>; open: () => void } {
  let open = () => {};
  const promise = new Promise<void>((resolve) => {
    open = resolve;
  });
  return { promise, open };
}
let logged: string[] = [];
const realConsole = { ...console };

function json(data: unknown, status = 200): Response {
  return new Response(JSON.stringify({ data }), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

beforeEach(() => {
  calls = [];
  logged = [];
  veleroStatus = {
    detected: true,
    bslCount: 1,
    vslCount: 0,
    nodeAgent: true,
    lastChecked: "",
  };
  statusGate = null;
  statusFails = false;
  for (const level of ["log", "info", "warn", "error", "debug"] as const) {
    console[level] = (...args: unknown[]) => {
      logged.push(args.map(String).join(" "));
    };
  }
  globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
    const url = String(input);
    calls.push({
      url,
      method: init?.method ?? "GET",
      body: typeof init?.body === "string" ? JSON.parse(init.body) : null,
    });
    if (url.endsWith("/v1/resources/namespaces")) {
      return json(
        ["default", "prod", "staging", "dev"].map((n) => ({
          metadata: { name: n },
        })),
      );
    }
    if (url.endsWith("/v1/velero/status")) {
      if (statusGate) await statusGate;
      if (statusFails) {
        return new Response(
          JSON.stringify({ error: { code: 500, message: "boom" } }),
          { status: 500, headers: { "Content-Type": "application/json" } },
        );
      }
      return json(veleroStatus);
    }
    if (url.endsWith("/v1/velero/locations")) {
      return json({
        backupStorageLocations: [
          { name: "s3-main", provider: "aws", default: true },
          { name: "gcs-alt", provider: "gcp", default: false },
        ],
      });
    }
    if (url.endsWith("/v1/velero/backups")) {
      return json([
        { name: "nightly-1", phase: "Completed" },
        { name: "broken-1", phase: "Failed" },
      ]);
    }
    if (url.endsWith("/v1/users")) return json({ id: "u1" }, 201);
    return json({ yaml: "kind: Preview\n" });
  }) as typeof fetch;
});

afterEach(() => {
  setAccessToken(null);
  Object.assign(console, realConsole);
});

afterAll(() => {
  globalThis.fetch = bunFetch;
});

/** The active entry in the step rail. */
function currentStep(): string {
  return document.querySelector('[aria-current="step"]')?.textContent ?? "";
}

function type(el: HTMLElement, value: string) {
  fireEvent.input(el, { target: { value } });
}

function click(el: HTMLElement) {
  fireEvent.click(el);
}

async function next(label: RegExp = /^Continue/) {
  await act(async () => {
    click(body().getByRole("button", { name: label }));
  });
}

function callTo(path: string): Call | undefined {
  return calls.find((c) => c.url.endsWith(path));
}

async function sentTo(path: string) {
  await waitFor(() => expect(callTo(path)).toBeDefined());
  return callTo(path)?.body as Record<string, unknown>;
}

function leaveIsBlocked(): boolean {
  const event = new Event("beforeunload", { cancelable: true });
  globalThis.dispatchEvent(event);
  return event.defaultPrevented;
}

/** Selects exactly these options of a multi-select, then fires change. */
function selectOptions(select: HTMLElement, values: string[]) {
  for (const opt of Array.from((select as HTMLSelectElement).options)) {
    opt.selected = values.includes(opt.value);
  }
  fireEvent.change(select);
}

// -------------------------------------------------------------------- User

const PASSWORD = "Sup3r-secret-pw";

function fillUser(password = PASSWORD, confirm = PASSWORD) {
  type(body().getByPlaceholderText("e.g. john.doe"), "jane.doe");
  type(body().getByPlaceholderText("Minimum 8 characters"), password);
  type(body().getByPlaceholderText("Re-enter password"), confirm);
}

test("User: valid account then Continue reaches the review step", async () => {
  render(<UserWizard onClose={() => {}} />);
  fillUser();
  await next();
  await waitFor(() => body().getByText("Summary"));
  expect(body().queryByPlaceholderText("e.g. john.doe")).toBeNull();
});

test("User: an empty username shows its error and does not advance", async () => {
  render(<UserWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("Minimum 8 characters"), PASSWORD);
  type(body().getByPlaceholderText("Re-enter password"), PASSWORD);
  await next();
  body().getByText(
    "Must start with alphanumeric, can contain letters, numbers, _, ., @, -",
  );
  body().getByPlaceholderText("e.g. john.doe");
});

test("User: mismatched passwords block Continue", async () => {
  render(<UserWizard onClose={() => {}} />);
  fillUser(PASSWORD, "something-else-1");
  await next();
  body().getByText("Passwords do not match");
  body().getByPlaceholderText("e.g. john.doe");
});

test("User: a too-short password blocks Continue", async () => {
  render(<UserWizard onClose={() => {}} />);
  fillUser("short", "short");
  await next();
  body().getByText("Must be 8-128 characters");
  body().getByPlaceholderText("e.g. john.doe");
});

test("User: a reserved k8s group blocks Continue", async () => {
  render(<UserWizard onClose={() => {}} />);
  fillUser();
  click(body().getByRole("button", { name: /Advanced: Kubernetes identity/ }));
  type(
    body().getByPlaceholderText("e.g. team-a, operators"),
    "dev,system:masters",
  );
  await next();
  body().getByText("Cannot include 'system:masters' (bypasses all RBAC)");
});

test("User: closing Advanced drops the typed k8s username from the review", async () => {
  render(<UserWizard onClose={() => {}} />);
  fillUser();
  const advanced = () =>
    click(
      body().getByRole("button", { name: /Advanced: Kubernetes identity/ }),
    );
  advanced();
  type(body().getByPlaceholderText("jane.doe"), "jane-k8s");
  advanced();
  await next();
  await waitFor(() => body().getByText("Summary"));
  expect(body().queryByText("jane-k8s")).toBeNull();
});

test("User: a blocking error in a closed Advanced section opens it", async () => {
  render(<UserWizard onClose={() => {}} />);
  fillUser();
  const advanced = () =>
    click(
      body().getByRole("button", { name: /Advanced: Kubernetes identity/ }),
    );
  advanced();
  type(body().getByPlaceholderText("e.g. team-a, operators"), "system:masters");
  advanced();
  await next();
  body().getByText("Cannot include 'system:masters' (bypasses all RBAC)");
});

test("User: typing marks the wizard dirty", () => {
  render(<UserWizard onClose={() => {}} />);
  expect(leaveIsBlocked()).toBe(false);
  type(body().getByPlaceholderText("e.g. john.doe"), "x");
  expect(leaveIsBlocked()).toBe(true);
});

test("User: Create User posts the typed username, roles and k8s identity, and the password stays out of URLs, logs and the page", async () => {
  render(<UserWizard onClose={() => {}} />);
  fillUser();
  click(body().getByLabelText("Admin role"));
  click(body().getByRole("button", { name: /Advanced: Kubernetes identity/ }));
  type(body().getByPlaceholderText("jane.doe"), "jane-k8s");
  type(body().getByPlaceholderText("e.g. team-a, operators"), "dev, ops");
  await next();
  await waitFor(() => body().getByText("Summary"));
  expect(document.body.textContent).not.toContain(PASSWORD);
  await next(/^Create user/);
  const sent = await sentTo("/v1/users");
  expect(sent.username).toBe("jane.doe");
  expect(sent.password).toBe(PASSWORD);
  expect(sent.roles).toEqual(["admin"]);
  expect(sent.k8sUsername).toBe("jane-k8s");
  expect(sent.k8sGroups).toEqual(["dev", "ops"]);
  expect(callTo("/v1/users")?.method).toBe("POST");
  for (const c of calls) expect(c.url).not.toContain(PASSWORD);
  for (const line of logged) expect(line).not.toContain(PASSWORD);
  await waitFor(() => body().getByText("User created"));
  expect(document.body.textContent).not.toContain(PASSWORD);
});

test("User: a failed create shows the error and stays on review", async () => {
  const ok = globalThis.fetch;
  globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
    if (String(input).endsWith("/v1/users")) {
      return new Response(
        JSON.stringify({ error: { code: 409, message: "user exists" } }),
        { status: 409, headers: { "Content-Type": "application/json" } },
      );
    }
    return ok(input as string, init);
  }) as typeof fetch;
  render(<UserWizard onClose={() => {}} />);
  fillUser();
  await next();
  await next(/^Create user/);
  await waitFor(() => body().getByText(/user exists/));
  expect(body().queryByText("User created")).toBeNull();
});

// ------------------------------------------------------------ Velero backup

test("VeleroBackup: a valid name then Continue advances and posts the preview", async () => {
  render(<VeleroBackupWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("my-backup"), "my-backup-1");
  await next();
  await waitFor(() => expect(currentStep()).toContain("Review"));
  expect(callTo("/v1/wizards/velero-backup/preview")).toBeDefined();
});

test("VeleroBackup: an invalid name shows its error and does not advance", async () => {
  render(<VeleroBackupWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("my-backup"), "Not A Label");
  await next();
  body().getByText("Must be a valid DNS label (lowercase, hyphens allowed)");
  expect(currentStep()).toContain("Configure");
  expect(callTo("/v1/wizards/velero-backup/preview")).toBeUndefined();
});

test("VeleroBackup: the preview carries the typed name, selected namespaces, storage location and TTL", async () => {
  render(<VeleroBackupWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("my-backup"), "typed-backup");
  await waitFor(() => body().getByText(/gcs-alt/));
  selectOptions(body().getByLabelText("Include namespaces"), [
    "prod",
    "staging",
  ]);
  fireEvent.change(body().getByLabelText("Storage location"), {
    target: { value: "gcs-alt" },
  });
  fireEvent.change(body().getByLabelText("Retention (TTL)"), {
    target: { value: "168h" },
  });
  fireEvent.change(body().getByLabelText("Volume data"), {
    target: { value: "none" },
  });
  await next();
  const sent = await sentTo("/v1/wizards/velero-backup/preview");
  expect(sent.name).toBe("typed-backup");
  expect(sent.includedNamespaces).toEqual(["prod", "staging"]);
  expect(sent.excludedNamespaces).toBeUndefined();
  expect(sent.storageLocation).toBe("gcs-alt");
  expect(sent.ttl).toBe("168h");
  expect(sent.snapshotVolumes).toBe(false);
  expect(sent.defaultVolumesToFsBackup).toBe(false);
});

// ------------------------------------------------- Velero volume data method

// A cluster with node-agent and no snapshot location can only save volume
// data by file-system backup. Snapshots alone saved nothing there, silently.
test("VeleroBackup: with node-agent running, volume data defaults to file-system backup", async () => {
  render(<VeleroBackupWizard onClose={() => {}} />);
  await waitFor(() => expect(callTo("/v1/velero/status")).toBeDefined());
  type(body().getByPlaceholderText("my-backup"), "fs-default");
  await next();
  const sent = await sentTo("/v1/wizards/velero-backup/preview");
  expect(sent.defaultVolumesToFsBackup).toBe(true);
  expect(sent.snapshotVolumes).toBe(false);
});

test("VeleroBackup: with a snapshot location and no node-agent, volume data defaults to snapshots", async () => {
  veleroStatus = { ...veleroStatus, nodeAgent: false, vslCount: 1 };
  render(<VeleroBackupWizard onClose={() => {}} />);
  await waitFor(() =>
    expect(
      (body().getByLabelText("Volume data") as HTMLSelectElement).value,
    ).toBe("snapshot"),
  );
  type(body().getByPlaceholderText("my-backup"), "snap-default");
  await next();
  const sent = await sentTo("/v1/wizards/velero-backup/preview");
  expect(sent.snapshotVolumes).toBe(true);
  expect(sent.defaultVolumesToFsBackup).toBe(false);
});

test("VeleroBackup: choosing snapshots with no snapshot location warns that no volume data is saved", async () => {
  render(<VeleroBackupWizard onClose={() => {}} />);
  await waitFor(() => expect(callTo("/v1/velero/status")).toBeDefined());
  fireEvent.change(body().getByLabelText("Volume data"), {
    target: { value: "snapshot" },
  });
  await waitFor(() =>
    body().getByText(/no volume snapshot location/i, { exact: false }),
  );
});

test("VeleroBackup: file-system backup without a ready node-agent warns", async () => {
  veleroStatus = { ...veleroStatus, nodeAgent: false };
  render(<VeleroBackupWizard onClose={() => {}} />);
  await waitFor(() =>
    body().getByText(/node-agent is not running/i, { exact: false }),
  );
});

test("VeleroSchedule: with node-agent running, the schedule's backups use file-system backup", async () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  await waitFor(() => expect(callTo("/v1/velero/status")).toBeDefined());
  type(body().getByLabelText(/Schedule name/), "nightly");
  await next();
  const sent = await sentTo("/v1/wizards/velero-schedule/preview");
  expect(sent.defaultVolumesToFsBackup).toBe(true);
  expect(sent.snapshotVolumes).toBe(false);
});

// A remote cluster's status carries no nodeAgent: k8sCenter cannot tell
// whether file-system backup can work there, and must say so rather than
// default to it in silence.
test("VeleroBackup: unknown node-agent readiness says file-system backup cannot be checked", async () => {
  veleroStatus = { detected: true, bslCount: 1, vslCount: 0, lastChecked: "" };
  render(<VeleroBackupWizard onClose={() => {}} />);
  await waitFor(() =>
    body().getByText(/cannot tell whether Velero's node-agent/i, {
      exact: false,
    }),
  );
  expect(
    (body().getByLabelText("Volume data") as HTMLSelectElement).value,
  ).toBe("fs-backup");
});

test("VeleroBackup: an unreadable Velero status says the choice cannot be checked", async () => {
  statusFails = true;
  render(<VeleroBackupWizard onClose={() => {}} />);
  await waitFor(() =>
    body().getByText(/could not read Velero's status/i, { exact: false }),
  );
});

test("VeleroBackup: the snapshot warning allows for CSI snapshots", async () => {
  render(<VeleroBackupWizard onClose={() => {}} />);
  await waitFor(() => expect(callTo("/v1/velero/status")).toBeDefined());
  fireEvent.change(body().getByLabelText("Volume data"), {
    target: { value: "snapshot" },
  });
  await waitFor(() =>
    body().getByText(/unless CSI snapshots are set up/i, { exact: false }),
  );
});

// A status answer that arrives late must never override what the user chose,
// or what the reviewed YAML preview already says.
test("VeleroBackup: a late status never overrides the user's choice", async () => {
  const late = gate();
  statusGate = late.promise;
  render(<VeleroBackupWizard onClose={() => {}} />);
  fireEvent.change(body().getByLabelText("Volume data"), {
    target: { value: "none" },
  });
  await act(async () => {
    late.open();
  });
  await waitFor(() => expect(callTo("/v1/velero/status")).toBeDefined());
  expect(
    (body().getByLabelText("Volume data") as HTMLSelectElement).value,
  ).toBe("none");
  type(body().getByPlaceholderText("my-backup"), "late-choice");
  await next();
  const sent = await sentTo("/v1/wizards/velero-backup/preview");
  expect(sent.snapshotVolumes).toBe(false);
  expect(sent.defaultVolumesToFsBackup).toBe(false);
});

test("VeleroBackup: a status arriving after Continue leaves the previewed choice in place", async () => {
  // This status would default to snapshots, unlike the fs-backup the form
  // starts on, so a late adoption would make the form and preview disagree.
  veleroStatus = { ...veleroStatus, nodeAgent: false, vslCount: 1 };
  const late = gate();
  statusGate = late.promise;
  render(<VeleroBackupWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("my-backup"), "late-preview");
  await next();
  const sent = await sentTo("/v1/wizards/velero-backup/preview");
  expect(sent.defaultVolumesToFsBackup).toBe(true);
  await act(async () => {
    late.open();
  });
  await act(async () => {
    click(body().getByRole("button", { name: /^Back/ }));
  });
  await waitFor(() => expect(currentStep()).toContain("Configure"));
  expect(
    (body().getByLabelText("Volume data") as HTMLSelectElement).value,
  ).toBe("fs-backup");
});

test("VeleroSchedule: snapshots and none send the matching template flags", async () => {
  for (const [method, snap, fs] of [
    ["snapshot", true, false],
    ["none", false, false],
  ] as const) {
    calls = [];
    const view = render(<VeleroScheduleWizard onClose={() => {}} />);
    await waitFor(() => expect(callTo("/v1/velero/status")).toBeDefined());
    fireEvent.change(body().getByLabelText("Volume data"), {
      target: { value: method },
    });
    type(body().getByLabelText(/Schedule name/), `sched-${method}`);
    await next();
    const sent = await sentTo("/v1/wizards/velero-schedule/preview");
    expect(sent.snapshotVolumes).toBe(snap);
    expect(sent.defaultVolumesToFsBackup).toBe(fs);
    view.unmount();
  }
});

test("VeleroSchedule: choosing snapshots with no snapshot location warns", async () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  await waitFor(() => expect(callTo("/v1/velero/status")).toBeDefined());
  fireEvent.change(body().getByLabelText("Volume data"), {
    target: { value: "snapshot" },
  });
  await waitFor(() =>
    body().getByText(/no volume snapshot location/i, { exact: false }),
  );
});

test("VeleroBackup: the default storage location is preselected", async () => {
  render(<VeleroBackupWizard onClose={() => {}} />);
  await waitFor(() =>
    expect(
      (body().getByLabelText("Storage location") as HTMLSelectElement).value,
    ).toBe("s3-main"),
  );
  type(body().getByPlaceholderText("my-backup"), "default-loc");
  await next();
  const sent = await sentTo("/v1/wizards/velero-backup/preview");
  expect(sent.storageLocation).toBe("s3-main");
});

test("VeleroBackup: typing marks the wizard dirty", () => {
  render(<VeleroBackupWizard onClose={() => {}} />);
  expect(leaveIsBlocked()).toBe(false);
  type(body().getByPlaceholderText("my-backup"), "x");
  expect(leaveIsBlocked()).toBe(true);
});

// ----------------------------------------------------------- Velero restore

test("Velero: the form and the review say which namespaces are covered", async () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  body().getByText("0 selected. Every namespace will be backed up.");
  await waitFor(() => body().getByRole("option", { name: "prod" }));
  selectOptions(body().getByLabelText("Include namespaces"), ["prod"]);
  const only =
    "Only 1 namespace will be backed up: prod. All other namespaces are left out.";
  body().getByText(`1 selected. ${only}`);
  type(body().getByPlaceholderText("daily-backup"), "nightly");
  await next();
  await waitFor(() => body().getByText(only));
});

async function pickBackup(name = "nightly-1") {
  await waitFor(() => body().getByText(/nightly-1/));
  fireEvent.change(body().getByLabelText("Source backup"), {
    target: { value: name },
  });
}

test("VeleroRestore: a chosen backup then Continue advances", async () => {
  render(<VeleroRestoreWizard onClose={() => {}} />);
  expect(currentStep()).toContain("Configure");
  await pickBackup();
  await next();
  await waitFor(() => expect(currentStep()).toContain("Review"));
});

test("VeleroRestore: no backup and no name shows both errors and does not advance", async () => {
  render(<VeleroRestoreWizard onClose={() => {}} />);
  await next();
  body().getByText("Backup is required");
  body().getByText("Must be a valid DNS label");
  expect(currentStep()).toContain("Configure");
  expect(callTo("/v1/wizards/velero-restore/preview")).toBeUndefined();
});

test("VeleroRestore: only completed or partially failed backups are offered", async () => {
  render(<VeleroRestoreWizard onClose={() => {}} />);
  await waitFor(() => body().getByText(/nightly-1/));
  expect(body().queryByText(/broken-1/)).toBeNull();
});

test("VeleroRestore: choosing a backup derives the restore name, and the preview carries the typed values", async () => {
  render(<VeleroRestoreWizard onClose={() => {}} />);
  await pickBackup();
  const nameInput = body().getByPlaceholderText(
    "my-restore",
  ) as HTMLInputElement;
  await waitFor(() => expect(nameInput.value).toMatch(/^nightly-1-restore-/));
  type(nameInput, "typed-restore");
  selectOptions(body().getByLabelText("Include namespaces"), ["dev"]);
  click(body().getByLabelText("Restore persistent volumes"));
  await next();
  const sent = await sentTo("/v1/wizards/velero-restore/preview");
  expect(sent.name).toBe("typed-restore");
  expect(sent.backupName).toBe("nightly-1");
  expect(sent.includedNamespaces).toEqual(["dev"]);
  expect(sent.restorePVs).toBe(false);
});

test("VeleroRestore: a namespace the backup names but the cluster lost can be chosen", async () => {
  const stub = globalThis.fetch;
  globalThis.fetch = (async (input: unknown, init?: RequestInit) =>
    String(input).endsWith("/v1/velero/backups")
      ? json([
          {
            name: "nightly-1",
            phase: "Completed",
            includedNamespaces: ["deleted-ns"],
          },
        ])
      : stub(input as string, init)) as typeof fetch;
  render(<VeleroRestoreWizard onClose={() => {}} />);
  await pickBackup();
  body().getByRole("option", { name: "deleted-ns" });
});

test("VeleroRestore: a backup named in the page's parameter is preselected", async () => {
  render(<VeleroRestoreWizard onClose={() => {}} backup="nightly-1" />);
  await waitFor(() =>
    expect(
      (body().getByLabelText("Source backup") as HTMLSelectElement).value,
    ).toBe("nightly-1"),
  );
  expect(
    (body().getByPlaceholderText("my-restore") as HTMLInputElement).value,
  ).toMatch(/^nightly-1-restore-/);
});

test("VeleroRestore: typing marks the wizard dirty", () => {
  render(<VeleroRestoreWizard onClose={() => {}} />);
  expect(leaveIsBlocked()).toBe(false);
  type(body().getByPlaceholderText("my-restore"), "x");
  expect(leaveIsBlocked()).toBe(true);
});

// ---------------------------------------------------------- Velero schedule

test("VeleroSchedule: a valid name then Continue advances and posts the preview", async () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("daily-backup"), "nightly");
  await next();
  await waitFor(() => expect(currentStep()).toContain("Review"));
  expect(callTo("/v1/wizards/velero-schedule/preview")).toBeDefined();
});

test("VeleroSchedule: an empty name shows its error and does not advance", async () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  await next();
  body().getByText(
    "Must be a valid DNS label (lowercase, hyphens allowed, 1-63 chars)",
  );
  expect(currentStep()).toContain("Configure");
});

test("VeleroSchedule: a cron field without five parts blocks Continue", async () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("daily-backup"), "nightly");
  type(body().getByPlaceholderText("0 0 * * *"), "* * *");
  await next();
  body().getByText("Must be a valid cron expression (5 fields)");
  expect(callTo("/v1/wizards/velero-schedule/preview")).toBeUndefined();
});

test("VeleroSchedule: an emptied cron field is required", async () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("daily-backup"), "nightly");
  type(body().getByPlaceholderText("0 0 * * *"), "");
  await next();
  body().getByText("Cron schedule is required");
});

test("VeleroSchedule: a preset fills the cron field and the preview carries the typed values", async () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  type(body().getByPlaceholderText("daily-backup"), "typed-schedule");
  click(body().getByRole("button", { name: /Weekly/ }));
  expect(
    (body().getByPlaceholderText("0 0 * * *") as HTMLInputElement).value,
  ).toBe("0 0 * * 0");
  await waitFor(() => body().getByText(/prod/));
  selectOptions(body().getByLabelText("Include namespaces"), ["prod"]);
  click(body().getByLabelText(/Create paused/));
  await next();
  const sent = await sentTo("/v1/wizards/velero-schedule/preview");
  expect(sent.name).toBe("typed-schedule");
  expect(sent.schedule).toBe("0 0 * * 0");
  expect(sent.includedNamespaces).toEqual(["prod"]);
  expect(sent.paused).toBe(true);
  expect(sent.ttl).toBe("720h");
});

test("VeleroSchedule: typing marks the wizard dirty", () => {
  render(<VeleroScheduleWizard onClose={() => {}} />);
  expect(leaveIsBlocked()).toBe(false);
  type(body().getByPlaceholderText("daily-backup"), "x");
  expect(leaveIsBlocked()).toBe(true);
});
