import { afterEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import {
  body,
  fireEvent,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const original = globalThis.fetch;
setupDom({ browser: true });
const { default: AccessManagement } = await import("./AccessManagement.tsx");

const data = (value: unknown) => Response.json({ data: value });
const target = {
  id: "east",
  generation: "g1",
  status: "ready",
  namespaces: ["dev"],
  revision: 8,
};
function mount(
  handle: (path: string, opts: RequestInit) => Response,
  admin = false,
  provider = "local",
) {
  setAccessToken("test-session");
  const paths: string[] = [];
  globalThis.fetch = (async (input: string, opts: RequestInit) => {
    const path = String(input).replace("/api/v1/", "");
    paths.push(path);
    if (path === "auth/me")
      return data({
        managedAccess: true,
        user: { username: "alice", provider, roles: admin ? ["admin"] : [] },
      });
    return handle(path, opts);
  }) as unknown as typeof globalThis.fetch;
  render(<AccessManagement />);
  return paths;
}
afterEach(() => {
  globalThis.fetch = original;
  setAccessToken(null);
});

test("unassigned member retains account controls without a local fallback", async () => {
  const paths = mount(() => data([]));
  await settle();
  expect(body().getByText(/No clusters assigned/)).toBeTruthy();
  expect(body().getByText("Account")).toBeTruthy();
  expect(body().queryByText("Assignments")).toBeNull();
  expect(paths).toEqual(["auth/me", "access/targets"]);
});

for (const provider of ["ldap", "oidc"]) {
  test(`standalone account directs ${provider} users to their own provider`, async () => {
    const paths = mount(() => data([]), false, provider);
    await settle();
    fireEvent.click(body().getByText("Account"));
    await settle();
    expect(
      body().getByText(/Manage your sign-in methods/).textContent,
    ).toContain(provider.toUpperCase());
    expect(paths.some((path) => path.includes("passkey"))).toBe(false);
  });
}

test("pending targets reappear with their generation and can be cancelled", async () => {
  const pending = [
    {
      id: "east-123",
      generation: "2027-01-01T12:00:00Z",
      name: "east",
      displayName: "East test",
      apiServerUrl: "https://api.example.org:6443",
      expiresAt: "2027-01-01T12:15:00Z",
      status: "pending",
    },
  ];
  const paths = mount((path, opts) => {
    if (path === "access/targets") return data([]);
    if (path === "admin/access/targets/east-123" && opts.method === "DELETE") {
      pending.pop();
      return new Response(null, { status: 204 });
    }
    const items = path === "admin/access/pending" ? pending : [];
    return data({
      items,
      total: items.length,
      installationId: "test",
      revision: 3,
    });
  }, true);
  await settle();
  fireEvent.click(body().getByText("Targets"));
  await settle();
  expect(body().getByText(/east-123/)).toBeTruthy();
  expect(body().getByText(/2027-01-01T12:00:00Z/)).toBeTruthy();
  fireEvent.click(body().getByText("Cancel reservation"));
  await settle();
  expect(paths).toContain("admin/access/targets/east-123");
  expect(body().queryByText(/east-123/)).toBeNull();
  expect(paths.filter((path) => path === "admin/access/pending")).toHaveLength(
    2,
  );
});

test("administrator changes are local-only and require an explicit review", async () => {
  const people = [
    { ID: "member", Provider: "local", DisplayName: "Member" },
    { ID: "directory", Provider: "oidc", DisplayName: "Directory member" },
    {
      ID: "admin",
      Provider: "local",
      DisplayName: "Admin",
      PlatformAdmin: true,
    },
    {
      ID: "suspended",
      Provider: "local",
      DisplayName: "Paused",
      Suspended: true,
    },
    {
      ID: "deleted",
      Provider: "local",
      DisplayName: "Gone",
      Suspended: true,
      Deleted: true,
    },
  ];
  const writes: unknown[] = [];
  mount((path, opts) => {
    if (path === "access/targets") return data([]);
    if (opts.method === "POST") {
      const change = JSON.parse(String(opts.body));
      writes.push(change);
      return path === "admin/access/preview"
        ? data({
            ID: "review",
            Revision: 3,
            ExpiresAt: new Date(Date.now() + 60000).toISOString(),
            Change: change,
          })
        : data({ revision: 4 });
    }
    const items = path === "admin/access/principals" ? people : [];
    return data({
      items,
      total: items.length,
      installationId: "test",
      revision: 3,
    });
  }, true);
  await settle();
  fireEvent.click(body().getByText("Directory"));
  await settle();
  expect(body().getByText("Reactivate")).toBeTruthy();
  expect(body().getByText("Remove administrator access")).toBeTruthy();
  fireEvent.click(body().getByText("Make administrator"));
  fireEvent.input(body().getByLabelText("Reason"), {
    target: { value: "Coverage" },
  });
  fireEvent.click(body().getByText("Preview impact"));
  await settle();
  expect(writes).toEqual([
    {
      Administrators: [{ PrincipalID: "member", Action: "promote" }],
      Reason: "Coverage",
    },
  ]);
  expect(body().getByText("Member → Platform administrator")).toBeTruthy();
  expect(body().getByText(/ends the user's sessions/)).toBeTruthy();
  fireEvent.click(body().getByText("Confirm change"));
  await settle();
  expect(writes[1]).toEqual({ previewId: "review" });
});

test("API origin must include a port and no trailing slash", async () => {
  const writes: string[] = [];
  mount((path, opts) => {
    if (opts.method === "POST") writes.push(path);
    return path === "access/targets"
      ? data([])
      : data({ items: [], total: 0, installationId: "test", revision: 3 });
  }, true);
  await settle();
  fireEvent.click(body().getByText("Targets"));
  await settle();
  fireEvent.input(body().getByLabelText("Name"), { target: { value: "east" } });
  fireEvent.input(body().getByLabelText(/Cluster CA/), {
    target: { value: "test CA" },
  });
  const url = body().getByLabelText(/API origin/);
  for (const value of [
    "https://example.org:6443/",
    "https://example.org",
    "https://example.org:6443/path",
  ]) {
    fireEvent.input(url, { target: { value } });
    fireEvent.click(body().getByText("Reserve target"));
    await settle();
    expect(body().getByRole("alert").textContent).toContain("trailing slash");
  }
  expect(writes).toHaveLength(0);
  fireEvent.input(url, { target: { value: "https://example.org:443" } });
  fireEvent.click(body().getByText("Reserve target"));
  await settle();
  expect(writes).toEqual(["admin/access/targets"]);
});

test("expired external evidence offers fresh sign-in without replay", async () => {
  const paths = mount(() =>
    Response.json(
      { error: { reason: "membership_renewal_required", message: "expired" } },
      { status: 403 },
    ),
  );
  await settle();
  expect(body().getByText("Sign in again")).toBeTruthy();
  expect(paths.filter((p) => p === "access/targets")).toHaveLength(1);
});

test("only full namespace permissions enable a list, switches clear stale rows", async () => {
  const calls: Array<[string, Headers]> = [];
  const paths = mount((path, opts) => {
    calls.push([path, new Headers(opts.headers)]);
    if (path === "access/targets")
      return data([target, { ...target, id: "west", namespaces: ["prod"] }]);
    if (path.includes("permissions"))
      return data({
        ...target,
        namespace: "dev",
        complete: true,
        rules: [
          { resource: "pods", group: "", subresource: "", verbs: ["list"] },
        ],
      });
    return data({
      items: [{ metadata: { name: "example", uid: "u", namespace: "dev" } }],
    });
  });
  await settle();
  fireEvent.click(body().getByText("east"));
  await settle();
  fireEvent.change(body().getByLabelText(/Namespace/), {
    target: { value: "dev" },
  });
  await settle();
  expect(body().getByText("example")).toBeTruthy();
  expect(calls[0][1].has("X-Cluster-ID")).toBe(false);
  expect(paths).toContain("access/targets/east/namespaces/dev/pods");
  for (const [path, h] of calls) {
    if (path === "access/targets") continue;
    expect(h.get("X-Cluster-ID")).toBe("east");
    expect(h.get("X-Cluster-Generation")).toBe("g1");
  }
  fireEvent.click(body().getByText("west"));
  await settle();
  expect(body().queryByText("example")).toBeNull();
  expect(body().queryByText("dev")).toBeNull();
  fireEvent.change(body().getByLabelText(/Namespace/), {
    target: { value: "prod" },
  });
  await settle();
  expect(body().getByRole("alert").textContent).toContain(
    "Permissions changed",
  );
  expect(paths).not.toContain("access/targets/west/namespaces/prod/pods");
});

test("administrator previews a local group and commits the reviewed ID with a retry key", async () => {
  const changes: { path: string; request: unknown; key: string | null }[] = [];
  mount((path, opts) => {
    if (path === "access/targets") return data([]);
    if (opts.method === "POST") {
      changes.push({
        path,
        request: JSON.parse(String(opts.body)),
        key: new Headers(opts.headers).get("Idempotency-Key"),
      });
      if (path.endsWith("preview"))
        return data({
          ID: "pv",
          Change: JSON.parse(String(opts.body)),
          Revision: 5,
          ExpiresAt: new Date(Date.now() + 60000).toISOString(),
        });
      return data({ revision: 6 });
    }
    return data({ items: [], total: 0, revision: 5, installationId: "i" });
  }, true);
  await settle();
  fireEvent.click(body().getByText("Directory"));
  await settle();
  fireEvent.input(body().getByLabelText("Group name"), {
    target: { value: "testers" },
  });
  fireEvent.click(body().getByRole("button", { name: "Create group" }));
  await settle();
  fireEvent.input(body().getByLabelText("Reason"), {
    target: { value: "onboarding" },
  });
  fireEvent.click(body().getByText("Preview impact"));
  await settle();
  expect(changes[0].request).toEqual({
    CreateGroups: [{ Provider: "local", Instance: "local", Name: "testers" }],
    Reason: "onboarding",
  });
  expect(changes).toHaveLength(1);
  fireEvent.click(body().getByText("Confirm change"));
  await settle();
  expect(changes[1].request).toEqual({ previewId: "pv" });
  expect(changes[1].key).toHaveLength(36);
});
