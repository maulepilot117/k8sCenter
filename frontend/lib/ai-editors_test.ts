import { expect, test } from "bun:test";
import {
  agentConfig,
  connectionPayload,
  editorError,
  effectiveTools,
  providerNames,
  type Tool,
} from "./ai-editors.ts";
import { ApiError } from "./api.ts";

const template = {
  id: crypto.randomUUID(),
  revision: 4,
  shared: true,
  allowPersonal: true,
  kind: "litellm",
  endpoint: "https://approved.example",
};
test("personal rotations send only a key and pinned template, never browser-selected routing fields", () => {
  const form = new FormData();
  form.set("credential", "canary");
  form.set("templateId", template.id);
  form.set("endpoint", "https://changed.example");
  form.set("allowPersonal", "on");
  const body = connectionPayload(form, false, 2, [template]);
  expect(body).toEqual({
    operationId: expect.any(String),
    revision: 2,
    credential: "canary",
    templateId: template.id,
    templateRev: 4,
  });
  expect(() => connectionPayload(form, false, 2, [])).toThrow();
  expect(() =>
    connectionPayload(form, false, 2, [{ ...template, allowPersonal: false }]),
  ).toThrow();
  expect(JSON.stringify(template)).not.toContain("canary");
});
test("the shared editor rejects credentials in visible destination metadata and accidental key deletion", () => {
  const form = new FormData();
  form.set("kind", "litellm");
  form.set("endpoint", "https://user:key@example.test/v1");
  expect(() => connectionPayload(form, true, 0, [])).toThrow();
  form.set("endpoint", "https://example.test/v1?key=abc");
  expect(() => connectionPayload(form, true, 0, [])).toThrow();
  form.set("endpoint", template.endpoint);
  expect(() => connectionPayload(form, true, 1, [])).toThrow();
  form.set("credential", "new-key");
  expect(connectionPayload(form, true, 1, [])).toMatchObject({
    revision: 1,
    kind: "litellm",
    endpoint: template.endpoint,
    credential: "new-key",
  });
  expect(Object.keys(providerNames)).toHaveLength(12);
});
test("render only stable errors and never reflect a key from a failed mutation", () => {
  expect(editorError(new ApiError(400, 400, "key-canary"))).not.toContain(
    "key-canary",
  );
  expect(editorError(new Error("key-canary"))).not.toContain("key-canary");
  expect(editorError(new ApiError(409, 409))).toContain("Reload");
});
test("effective tools require the exact version and its selected field", () => {
  const tool = { id: "events", version: 1, field: "event" } as Tool;
  const cfg = agentConfig();
  cfg.tools = [{ id: "events", version: 1 }];
  cfg.fields = ["event"];
  expect(effectiveTools(cfg, [tool])).toEqual([tool]);
  expect(effectiveTools(cfg, [{ ...tool, version: 2 }])).toEqual([]);
  cfg.fields = [];
  expect(effectiveTools(cfg, [tool])).toEqual([]);
});
