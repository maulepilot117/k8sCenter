import { expect, test } from "bun:test";
import type { AISettings } from "@/lib/ai-api.ts";
import {
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { AgentEditor } = await import("./AgentEditor.tsx");
const { agentConfig } = await import("@/lib/ai-editors.ts");
const { useAuth } = await import("@/lib/auth.ts");
const { setAccessToken } = await import("@/lib/api.ts");

const settings: AISettings = {
  policies: {
    clusterId: "local",
    generation: "local",
    bindingId: "reg",
    revision: 1,
    grants: [],
  },
  agents: [],
  connections: [],
  tools: [],
  capabilities: [],
  budgets: [],
  audit: [],
  models: [],
  retention: null,
  usage: null,
  gatewayOnly: false,
  incomplete: false,
};

test("new agents default to automatic output and no active time limit", () => {
  render(<AgentEditor settings={settings} reload={() => {}} />);
  fireEvent.click(body().getByRole("button", { name: "New agent" }));
  const limit = body().getByRole("spinbutton", {
    name: /Active time limit/,
  }) as HTMLInputElement;
  expect(limit.value).toBe("0");
  expect(limit.required).toBe(true);
  expect(limit.min).toBe("0");
  expect(limit.max).toBe("900");
  const output = body().getByRole("spinbutton", {
    name: /Output token limit/,
  }) as HTMLInputElement;
  expect(output.value).toBe("0");
  expect(output.required).toBe(true);
  expect(output.min).toBe("0");
  expect(output.max).toBe("16384");
  expect(output.step).toBe("1");
  for (const invalid of ["", "-1", "1.5", "16385"]) {
    output.value = invalid;
    expect(output.checkValidity()).toBe(false);
  }
  body().getByText(/4,096.*LM Studio.*1,024/);
  for (const name of ["Tool calls", "Byte limit"])
    expect(body().getByRole("spinbutton", { name }).getAttribute("min")).toBe(
      "1",
    );
});

test("agent revisions show the configured output limit and allow a reset to automatic", async () => {
  const connection = {
    id: "local",
    revision: 2,
    shared: true,
    hasCredential: true,
  };
  const agent = {
    id: crypto.randomUUID(),
    revision: 2,
    activeRev: 1,
    state: "draft" as const,
    action: "draft",
    changed: ["maxOutputTokens"],
    ownerId: "admin",
    publisherId: "admin",
    createdAt: new Date().toISOString(),
    config: {
      ...agentConfig(),
      name: "Support",
      description: "Support agent",
      instructions: "Review status",
      routeId: connection.id,
      routeRev: connection.revision,
      model: "demo",
      actorIds: ["admin"],
      namespaces: ["default"],
      maxOutputTokens: 16384,
    },
  };
  const savedFetch = globalThis.fetch;
  const writes: unknown[] = [];
  const { user } = useAuth();
  try {
    user.value = {
      id: "admin",
      username: "admin",
      provider: "local",
      aiEnabled: true,
      kubernetesUsername: "admin",
      kubernetesGroups: [],
      roles: ["admin"],
    };
    setAccessToken(
      `head.${btoa(JSON.stringify({ sub: "admin", provider: "local", sid: "editor" })).replaceAll("=", "")}.sig`,
    );
    globalThis.fetch = (async (_url: string, init: RequestInit) => {
      writes.push(JSON.parse(String(init.body)));
      return json({});
    }) as unknown as typeof fetch;
    render(
      <AgentEditor
        settings={{ ...settings, agents: [agent], connections: [connection] }}
        reload={() => {}}
      />,
    );
    const click = (name: string) =>
      fireEvent.click(body().getByRole("button", { name }));
    click("History");
    body().getByText("16,384 output tokens");
    click("Back to agents");
    click("Edit");
    const output = body().getByRole("spinbutton", {
      name: /Output token limit/,
    }) as HTMLInputElement;
    expect(output.value).toBe("16384");
    click("Synthetic test");
    await settle();
    fireEvent.change(output, { target: { value: "0" } });
    click("Save draft");
    await settle();
    expect(writes).toMatchObject([
      { expectedRev: 2, config: { maxOutputTokens: 16384 } },
      { expectedRev: 2, config: { maxOutputTokens: 0 } },
    ]);
  } finally {
    globalThis.fetch = savedFetch;
    setAccessToken(null);
    user.value = null;
  }
});
