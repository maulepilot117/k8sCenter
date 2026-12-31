import { afterEach, beforeEach, expect, test } from "bun:test";
import type { Grant, PolicySet } from "@/lib/ai-api.ts";
import type { AgentRevision } from "@/lib/ai-editors.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { GovernanceHarness } = await import(
  "@/src/test-utils/GovernanceHarness.tsx"
);
const { useAuth } = await import("@/lib/auth.ts");
const { setAccessToken } = await import("@/lib/api.ts");
const { currentTarget, switchCluster } = await import("@/lib/cluster.ts");
const { loadAISettings, adminCatalogPage } = await import("@/lib/ai-api.ts");
const { GrantSetup, guidedEdit } = await import("./GrantSetup.tsx");
const original = currentTarget();
const originalFetch = globalThis.fetch;
const admin = {
  id: "u-17",
  username: "reader",
  roles: ["admin"],
  kubernetesGroups: ["ops"],
  kubernetesUsername: "reader",
  provider: "local",
  aiEnabled: true,
};
const policy = {
  clusterId: "local",
  bindingId: "reg",
  generation: "local",
  revision: 3,
  grants: [],
};
const fields = ["prompt", "instructions", "output"];
const agents = [
  ["sre", "SRE", ["dependency-graph", "deployment-status"], 1],
  ["deployment", "Deployment", ["deployment-status"], 2],
  ["custom", "Log helper", ["logs"], 1],
] as const;
function resource(name: string, uid = "uid-1") {
  return {
    metadata: { name, uid, namespace: "prod" },
    spec: { containers: [{ name: "web" }] },
  };
}
let responses: Record<string, unknown>;
let writes: (PolicySet & { guidedGrant?: string })[];
let writeURL: string;
let conflict: boolean;
beforeEach(() => {
  switchCluster("local", "local");
  useAuth().user.value = admin;
  setAccessToken(
    "eyJhbGciOiJIUzI1NiJ9." +
      btoa(
        JSON.stringify({ sub: admin.id, provider: "local", sid: "grant" }),
      ).replaceAll("=", "") +
      ".c2ln",
  );
  writes = [];
  writeURL = "";
  conflict = false;
  responses = {
    "ai/me/models": { governed: true },
    "ai/admin/policies": policy,
    "ai/admin/connections": [
      {
        id: "r",
        revision: 2,
        kind: "anthropic",
        hasCredential: true,
        shared: true,
      },
    ],
    "ai/admin/models": { capabilities: [] },
    "ai/admin/agents": agents.map(([id, name, tools, maxLevel]) => ({
      id,
      revision: 4,
      activeRev: 4,
      state: "published",
      config: {
        name,
        maxLevel,
        tools: tools.map((id) => ({ id, version: 1 })),
        ...(id === "custom"
          ? {
              profile: "balanced",
              actorIds: ["u-17"],
              namespaces: ["prod"],
              fields: [...fields, "logs"],
              routeId: "r",
              routeRev: 2,
              clusterId: "local",
              bindingId: "reg",
              model: "approved",
            }
          : {}),
      },
    })),
    users: [
      {
        id: "u-882",
        username: "dev",
        displayName: "Devin",
        k8sUsername: "devo",
        k8sGroups: ["team,A"],
        roles: ["admin"],
      },
    ],
    "resources/namespaces": [{ metadata: { name: "prod" } }],
    "resources/deployments/prod": [resource("api")],
    "resources/deployments/prod/api": resource("api"),
    "resources/pods/prod": [resource("api")],
    "resources/pods/prod/api": resource("api"),
  };
  globalThis.fetch = (async (url: string, options: RequestInit) => {
    const path = String(url).split("/api/v1/")[1].split("?")[0];
    if (path === "ai/admin/policies" && options.method === "PUT") {
      writeURL = String(url);
      writes.push(JSON.parse(String(options.body)));
      if (conflict) return json({}, 409);
    }
    const result = await Promise.resolve(responses[path] ?? []);
    return result instanceof Response ? result : json(result);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  globalThis.fetch = originalFetch;
  useAuth().user.value = null;
  setAccessToken(null);
  switchCluster(original.clusterId, original.generation);
});
const change = (label: string, value: string) =>
  fireEvent.change(body().getByLabelText(label), { target: { value } });
const click = (name: string) =>
  fireEvent.click(body().getByRole("button", { name }));
const check = (label: string | RegExp) =>
  fireEvent.click(body().getByLabelText(label));
async function open() {
  render(<GovernanceHarness />);
  await settle();
  fireEvent.click(body().getByRole("tab", { name: "Cluster grants" }));
  await settle();
  click("Add grant");
  expect(body().queryByLabelText("Purpose")).toBeTruthy();
  change("Model", "approved");
}
async function browse() {
  click("Browse namespaces");
  await settle();
  change("Namespace", "prod");
  await settle();
}
test("guided grants reject mistyped local model paths before saving", async () => {
  responses["ai/admin/connections"] = [
    {
      id: "r",
      kind: "vllm",
      endpoint: "https://model.test/v1",
      revision: 2,
      hasCredential: true,
      shared: true,
    },
  ];
  await open();
  change("Model", "meta\\demo");
  expect(body().getByText(/forward slash/)).toBeTruthy();
  expect(writes).toHaveLength(0);
});
test("read-only investigation pins current UIDs and exact accounts, never role names", async () => {
  await open();
  click("Choose people and groups");
  await settle();
  change("Search people and groups", "Devin");
  check(/Devin/);
  change("Search people and groups", "");
  check(/team,A/);
  expect(body().queryAllByRole("checkbox", { name: /admin/ })).toHaveLength(0);
  await browse();
  check("Deployment prod/api");
  expect(writes).toHaveLength(0);
  click("Save grant");
  await settle();
  expect(writes[0]).toMatchObject({
    revision: 3,
    grants: [
      {
        routeId: "r",
        routeRev: 2,
        assignments: [{ model: "approved", agentId: "sre", agentRev: 4 }],
        rules: [
          {
            actorIds: ["u-882"],
            groups: ["team,A"],
            strict: true,
            profile: "restricted",
            maxLevel: 1,
            fields: [...fields, "graph", "status"],
            tools: ["dependency-graph", "deployment-status"],
            targets: ["apps/v1/deployments/prod/api/uid-1"],
            namespaces: ["prod"],
          },
        ],
      },
    ],
  });
  const days =
    (Date.parse(writes[0].grants[0].rules[0].expiresAt) - Date.now()) /
    86400000;
  expect(days).toBeGreaterThan(29.9);
  expect(days).toBeLessThan(30.1);
});
test("a live pin denial keeps the guided form open after the cached resource check passed", async () => {
  await open();
  await browse();
  check("Deployment prod/api");
  responses["ai/admin/policies"] = Response.json(
    { error: { reason: "grant_target_changed" } },
    { status: 403 },
  );
  click("Save grant");
  await settle();
  expect(writeURL).toBe("/api/v1/ai/admin/policies");
  expect(writes[0].guidedGrant).toBe(writes[0].grants[0].id);
  expect(document.body.textContent).toContain("reselect the resource");
  expect(body().queryByRole("button", { name: "Save grant" })).toBeTruthy();
});
test("log access requires explicit disclosure, a custom publication and a selected Pod", async () => {
  await open();
  change("Purpose", "logs");
  await browse();
  check("Pod prod/api");
  expect(
    (body().getByRole("button", { name: "Save grant" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
  check(/I understand/);
  click("Save grant");
  await settle();
  expect(writes[0].grants[0]).toMatchObject({
    assignments: [{ agentId: "custom", model: "approved" }],
    rules: [
      {
        actorIds: ["u-17"],
        profile: "balanced",
        maxLevel: 1,
        fields: [...fields, "logs"],
        tools: ["logs"],
        targets: ["core/v1/pods/prod/api/uid-1"],
      },
    ],
  });
});
for (const mode of ["new", "edit"]) {
  test(`logs grant (${mode}) uses the active publication behind a draft`, async () => {
    const publication = (responses["ai/admin/agents"] as AgentRevision[])[2];
    responses["ai/admin/agents"] = [
      {
        ...publication,
        state: "draft",
        revision: 5,
        config: { ...publication.config, name: "Draft", routeId: "other" },
        publication,
      },
    ];
    if (mode === "edit") {
      responses["ai/admin/policies"] = {
        ...policy,
        grants: [
          {
            ...prior,
            assignments: [
              { id: "a", agentId: "custom", agentRev: 4, model: "approved" },
            ],
            rules: [
              {
                ...prior.rules[1],
                actorIds: [admin.id],
                groups: [],
                profile: "balanced",
                fields: [...fields, "logs"],
                tools: ["logs"],
                targets: ["core/v1/pods/prod/api/uid-1"],
              },
            ],
          },
        ],
      };
      render(<GovernanceHarness />);
      await settle();
      fireEvent.click(body().getByRole("tab", { name: "Cluster grants" }));
      await settle();
      click("Edit grant");
      check(/Strict mode/);
    } else {
      await open();
      change("Purpose", "logs");
      await browse();
      check("Pod prod/api");
    }
    const picker = body().getByLabelText("Published agent");
    expect(picker.textContent).toContain("Log helper · v4");
    expect(picker.textContent).not.toContain("Draft");
    check(/I understand/);
    click("Save grant");
    await settle();
    expect(writes[0]?.grants[0].assignments).toEqual([
      {
        id: mode === "edit" ? "a" : expect.any(String),
        agentId: "custom",
        agentRev: 4,
        model: "approved",
      },
    ]);
  });
}
test("Advanced still stages the next revision of a draft with an active publication", async () => {
  const publication = (responses["ai/admin/agents"] as AgentRevision[])[2];
  responses["ai/admin/agents"] = [
    {
      ...publication,
      state: "draft",
      revision: 5,
      config: { ...publication.config, name: "Draft" },
      publication,
    },
  ];
  await open();
  change("Purpose", "logs");
  expect(body().getByLabelText("Published agent").textContent).not.toContain(
    "Draft",
  );
  click("Advanced");
  expect(body().getByLabelText("Agent revision").textContent).toContain(
    "Draft · v6 (next publication)",
  );
});
test("proposals allow status and level two only", async () => {
  await open();
  change("Purpose", "change");
  await browse();
  check("Deployment prod/api");
  click("Save grant");
  await settle();
  expect(writes[0].grants[0]).toMatchObject({
    assignments: [{ agentId: "deployment" }],
    rules: [
      {
        strict: true,
        profile: "restricted",
        maxLevel: 2,
        fields: [...fields, "status"],
        tools: ["deployment-status"],
      },
    ],
  });
});
for (const problem of ["recreated", 403, 404]) {
  test(`a ${problem} target cannot be saved until explicitly reselected`, async () => {
    await open();
    await browse();
    check("Deployment prod/api");
    responses["resources/deployments/prod/api"] =
      typeof problem === "number"
        ? json({}, problem)
        : resource("api", "uid-2");
    click("Save grant");
    await settle();
    expect(writes).toHaveLength(0);
    expect(document.body.textContent).toContain("Select it again");
    expect(
      (body().getByRole("button", { name: "Save grant" }) as HTMLButtonElement)
        .disabled,
    ).toBe(true);
  });
}
test("truncated lists show partial results and cannot select a 33rd target", async () => {
  responses["resources/deployments/prod"] = new Response(
    JSON.stringify({
      data: Array.from({ length: 33 }, (_, i) =>
        resource(`api-${i}`, `uid-${i}`),
      ),
      metadata: { truncated: true },
    }),
  );
  await open();
  await browse();
  expect(document.body.textContent).toContain("Partial list");
  for (let i = 0; i < 32; i++) check(`Deployment prod/api-${i}`);
  expect(
    (body().getByLabelText("Deployment prod/api-32") as HTMLInputElement)
      .disabled,
  ).toBe(true);
});
test("a cluster switch while checking identity cancels the save", async () => {
  const delayed = Promise.withResolvers<unknown>();
  responses["resources/deployments/prod/api"] = delayed.promise;
  await open();
  await browse();
  check("Deployment prod/api");
  click("Save grant");
  act(() => switchCluster("next", "new"));
  delayed.resolve(resource("api"));
  await settle();
  expect(writes).toHaveLength(0);
});
test("a conflict reloads the new policy instead of allowing a stale retry", async () => {
  await open();
  await browse();
  check("Deployment prod/api");
  conflict = true;
  responses["ai/admin/policies"] = { ...policy, revision: 9 };
  click("Save grant");
  await settle();
  expect(writes).toHaveLength(1);
  expect(document.body.textContent).toContain("Policy v9");
  expect(body().queryByRole("button", { name: "Save grant" })).toBeNull();
});

const prior = {
  id: "g",
  routeId: "r",
  routeRev: 2,
  assignments: [{ id: "a", agentId: "sre", agentRev: 4, model: "old" }],
  rules: [
    {
      effect: "deny",
      actorIds: ["denied"],
      expiresAt: "0001-01-01T00:00:00Z",
      strict: false,
      fields: [],
      tools: [],
      profile: "",
      namespaces: [],
      targets: [],
    },
    {
      effect: "allow",
      actorIds: ["u-882"],
      groups: ["team,A"],
      strict: false,
      profile: "restricted",
      maxLevel: 1,
      fields: [...fields, "graph", "status"],
      tools: ["dependency-graph", "deployment-status"],
      targets: ["apps/v1/deployments/prod/api/uid-1"],
      namespaces: ["prod"],
      expiresAt: "2099-01-01T12:00:10Z",
    },
  ],
} satisfies Grant;
async function existing() {
  responses["ai/admin/policies"] = { ...policy, grants: [prior] };
  render(<GovernanceHarness />);
  await settle();
  fireEvent.click(body().getByRole("tab", { name: "Cluster grants" }));
  await settle();
}

function addLocalSRE() {
  const rows = responses["ai/admin/agents"] as AgentRevision[];
  const agent = {
    ...rows[2],
    id: "e6ad7521-ed27-4838-9fd6-3900c0c9106d",
    config: {
      ...rows[2].config,
      name: "Local SRE",
      model: "old",
      profile: "restricted",
      actorIds: ["u-882"],
      fields: prior.rules[1].fields,
      tools: rows[0].config.tools,
    },
  };
  rows.push(agent);
  return {
    id: "local",
    model: "old",
    agentId: agent.id,
    agentRev: agent.revision,
  };
}

test("add a published Local SRE assignment without changing shared rules", async () => {
  const local = addLocalSRE();
  await existing();
  click("Add assignment");
  change("Published agent", local.agentId);
  click("Save assignment");
  await settle();
  expect(writes[0]?.grants).toEqual([
    {
      ...prior,
      assignments: [...prior.assignments, { ...local, id: expect.any(String) }],
    },
  ]);
});

test("workload default and approval exception are explicit, separate and scoped to one assignment", async () => {
  const local = addLocalSRE();
  const grant = { ...prior, assignments: [...prior.assignments, local] };
  responses["ai/admin/policies"] = { ...policy, grants: [grant] };
  render(<GovernanceHarness />);
  await settle();
  fireEvent.click(body().getByRole("tab", { name: "Cluster grants" }));
  await settle();
  const selector = body().getByLabelText(
    "Workload investigations",
  ) as HTMLSelectElement;
  expect(selector.textContent).toContain("Local SRE v4");
  expect(selector.textContent).not.toContain("Log helper");
  expect(selector.value).toBe("");
  expect(body().queryByLabelText(/Allow read-only workload/)).toBeNull();
  change("Workload investigations", "g/local");
  const toggle = body().getByLabelText(
    /Allow read-only workload/,
  ) as HTMLInputElement;
  expect(toggle.checked).toBe(false);
  check(/Allow read-only workload/);
  change("Workload investigations", "g/a");
  expect(toggle.checked).toBe(false);
  change("Workload investigations", "g/local");
  check(/Allow read-only workload/);
  change("New conversations", "g/a");
  click("Save defaults");
  await settle();
  expect(writes[0]?.grants).toEqual([
    {
      ...prior,
      assignments: [
        { ...prior.assignments[0], defaultFor: ["general"] },
        { ...local, defaultFor: ["workload"], autoReadWorkload: true },
      ],
    },
  ]);
});

test("removing a workload default also revokes automatic reads", async () => {
  const local = addLocalSRE();
  responses["ai/admin/policies"] = {
    ...policy,
    grants: [
      {
        ...prior,
        assignments: [
          ...prior.assignments,
          { ...local, defaultFor: ["workload"], autoReadWorkload: true },
        ],
      },
    ],
  };
  render(<GovernanceHarness />);
  await settle();
  fireEvent.click(body().getByRole("tab", { name: "Cluster grants" }));
  await settle();
  expect(
    (body().getByLabelText(/Allow read-only workload/) as HTMLInputElement)
      .checked,
  ).toBe(true);
  change("Workload investigations", "");
  click("Save defaults");
  await settle();
  expect(writes[0]?.grants).toEqual([
    { ...prior, assignments: [...prior.assignments, local] },
  ]);
});
for (const mode of ["guided", "advanced", "append"]) {
  test(`${mode} preserves the workload default and resets automatic reads only on shared edits`, async () => {
    const active = {
      ...prior.assignments[0],
      defaultFor: ["workload"],
      autoReadWorkload: true,
    };
    const rule =
      mode === "advanced"
        ? {
            ...prior.rules[1],
            fields: [...fields, "graph"],
            tools: ["dependency-graph"],
          }
        : prior.rules[1];
    responses["ai/admin/policies"] = {
      ...policy,
      grants: [
        { ...prior, rules: [prior.rules[0], rule], assignments: [active] },
      ],
    };
    render(<GovernanceHarness />);
    await settle();
    fireEvent.click(body().getByRole("tab", { name: "Cluster grants" }));
    await settle();
    if (mode === "append") {
      click("Add assignment");
      change("Model", "other");
      click("Save assignment");
      await settle();
      expect(writes[0]?.grants[0].assignments?.[0]).toEqual(active);
      return;
    }
    click("Edit grant");
    expect(!!body().queryByLabelText("Purpose")).toBe(mode === "guided");
    expect(
      body().getByText(/Saving this grant restores approval/),
    ).toBeTruthy();
    check(/Strict mode/);
    click("Save grant");
    await settle();
    expect(writes[0]?.grants[0].rules[1].strict).toBe(true);
    expect(writes[0]?.grants[0].assignments).toEqual([
      { ...prior.assignments[0], defaultFor: ["workload"] },
    ]);
  });
}

test("a guided edit preserves audience, denies, assignment and precise expiry when only consent changes", async () => {
  await existing();
  click("Edit grant");
  expect(!!body().queryByLabelText("Purpose")).toBe(true);
  check(/Strict mode/);
  click("Save grant");
  await settle();
  expect(writes[0].guidedGrant).toBe(prior.id);
  expect(writes[0]?.grants).toEqual([
    { ...prior, rules: [prior.rules[0], { ...prior.rules[1], strict: true }] },
  ]);
});
test("an added assignment inherits the original rules without merging or widening them", async () => {
  await existing();
  click("Add assignment");
  change("Model", "other");
  click("Save assignment");
  await settle();
  expect(writes[0].guidedGrant).toBe(prior.id);
  expect(writes[0]?.grants).toEqual([
    {
      ...prior,
      assignments: [
        ...prior.assignments,
        { id: expect.any(String), agentId: "sre", agentRev: 4, model: "other" },
      ],
    },
  ]);
});
test("a forbidden list can be retried and paged without dropping selected targets", async () => {
  responses["resources/deployments/prod"] = json({}, 403);
  await open();
  await browse();
  expect(document.body.textContent).toContain("Access denied");
  responses["resources/deployments/prod"] = new Response(
    JSON.stringify({ data: [resource("api")], metadata: { continue: "next" } }),
  );
  click("Retry");
  await settle();
  check("Deployment prod/api");
  responses["resources/deployments/prod"] = [resource("worker", "uid-2")];
  click("Load more");
  await settle();
  expect(
    (body().getByLabelText("Deployment prod/api") as HTMLInputElement).checked,
  ).toBe(true);
  expect(body().getByLabelText("Deployment prod/worker")).toBeTruthy();
});

test("missing logs support explains staging and the operator report before publication", async () => {
  responses["ai/admin/agents"] = (
    responses["ai/admin/agents"] as { id: string }[]
  ).filter((a) => a.id !== "custom");
  await open();
  expect(document.body.textContent).toContain("Only reader (me)");
  change("Purpose", "logs");
  expect(document.body.textContent).toContain("Advanced");
  expect(document.body.textContent).toMatch(/stage.*next.*revision/i);
  expect(document.body.textContent).toMatch(/operator.*tool support/i);
  expect(
    (body().getByRole("button", { name: "Save grant" }) as HTMLButtonElement)
      .disabled,
  ).toBe(true);
  expect(writes).toHaveLength(0);
});

for (const mode of ["create", "append", "edit"]) {
  test(`${mode} sends the exact reviewed assignment back to setup`, async () => {
    const { signal } = new AbortController();
    const settings = await loadAISettings(signal, true);
    settings.agents = await adminCatalogPage("agents", "local", 0, signal);
    const grant = {
      ...prior,
      assignments: [
        ...prior.assignments,
        { ...prior.assignments[0], id: "b", model: "second" },
      ],
    };
    const setup = {
      routeId: "r",
      rev: 2,
      model: "second",
      open: true,
      assignmentId: "b",
      agentId: "sre",
    };
    let result: Grant | undefined;
    let pick: unknown;
    const noop = () => {};
    render(
      <GrantSetup
        settings={settings}
        agents={settings.agents}
        routeId="r"
        setup={setup}
        appendTo={mode === "append" ? grant : undefined}
        edit={mode === "edit" ? guidedEdit(grant, settings.agents) : undefined}
        onRoute={noop}
        onAdvanced={noop}
        cancel={noop}
        busy={false}
        error=""
        save={(g: Grant, choice?: unknown) => {
          result = g;
          pick = choice;
        }}
      />,
    );
    if (mode === "create") {
      await browse();
      check("Deployment prod/api");
    }
    if (mode === "edit")
      expect((body().getByLabelText("Model") as HTMLInputElement).value).toBe(
        "second",
      );
    else change("Model", "replacement");
    click(mode === "append" ? "Save assignment" : "Save grant");
    await settle();
    expect(result?.assignments?.at(-1)?.id).toBeTruthy();
    expect(pick).toEqual({
      routeId: "r",
      rev: 2,
      model: mode === "edit" ? "second" : "replacement",
      assignmentId: mode === "edit" ? "b" : result?.assignments?.at(-1)?.id,
    });
  });
}
