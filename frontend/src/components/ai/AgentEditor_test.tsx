import { expect, test } from "bun:test";
import type { AISettings } from "@/lib/ai-api.ts";
import { body, fireEvent, render, setupDom } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { AgentEditor } = await import("./AgentEditor.tsx");

test("only the active time limit permits zero, and new agents default to it", () => {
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
  render(<AgentEditor settings={settings} reload={() => {}} />);
  fireEvent.click(body().getByRole("button", { name: "New agent" }));
  const limit = body().getByRole("spinbutton", {
    name: /Active time limit/,
  }) as HTMLInputElement;
  expect(limit.value).toBe("0");
  expect(limit.required).toBe(true);
  expect(limit.min).toBe("0");
  expect(limit.max).toBe("900");
  for (const name of ["Tool calls", "Byte limit"])
    expect(body().getByRole("spinbutton", { name }).getAttribute("min")).toBe(
      "1",
    );
});
