import { expect, test } from "bun:test";
import {
  contextRequest,
  logSelectionUnavailable,
  logWindow,
  makeTarget,
  normalizeContext,
} from "./ai-context.ts";

const pin = { clusterId: "remote", generation: "2026-03-04T04:05:06Z" };
const pod = makeTarget(pin, "pods", "dev", "api", "uid1")!;
const since = "2026-12-20T12:00:10.000000003Z";
const until = "2026-12-20T12:00:10.000000009Z";

test("specialist contexts only request a compatible authorized live read", () => {
  const report = makeTarget(
    pin,
    "vulnerabilityreports",
    "dev",
    "web",
    "report-uid",
  )!;
  expect(report?.version).toBe("v1alpha1");
  const context = normalizeContext(report, "findings", pin)!;
  const model = {
    agentId: "security",
    level: 1,
    profile: "balanced",
    fields: ["check"],
    tools: ["findings"],
  };
  expect(contextRequest(context, model)).toEqual({
    generation: pin.generation,
    intent: "investigate",
    tool: "findings",
    target:
      "aquasecurity.github.io/v1alpha1/vulnerabilityreports/dev/web/report-uid",
  });
  expect(contextRequest(context, { ...model, fields: [] })).toBeNull();
  expect(contextRequest(context, { ...model, tools: ["metadata"] })).toBeNull();
  expect(normalizeContext(report, "change-history", pin)).toBeNull();
  expect(normalizeContext(report, "investigate", pin)).toBeNull();
  expect(
    normalizeContext(report, "findings", { ...pin, generation: "other" }),
  ).toBeNull();
  const cost = normalizeContext(pod, "resource-requests", pin)!;
  expect(
    contextRequest(cost, {
      ...model,
      agentId: "cost-optimization",
      tools: ["resource-requests"],
    })?.tool,
  ).toBe("resource-requests");
});

test("a selection must still fit the live lookback and bounded tail", () => {
  const now = Date.parse(since) + 60_000;
  expect(logSelectionUnavailable(since, [], now)).toBe(false);
  expect(logSelectionUnavailable(since, [], now + 3_600_000)).toBe(true);
  const lines = Array.from({ length: 200 }, () => ({ raw: `${until} later` }));
  expect(logSelectionUnavailable(since, lines, now)).toBe(true);
  expect(logSelectionUnavailable(since, lines.slice(1), now)).toBe(false);
  lines[0].raw = "2026-12-20T12:00:09Z earlier";
  expect(logSelectionUnavailable(since, lines, now)).toBe(false);
});

test("selected log window retains nanoseconds and never carries line data", () => {
  const lines = [since, until].map((ts) => ({ raw: `${ts} log-canary` }));
  expect(logWindow([{ raw: `${since}!` }], 0, 0)).toBeNull();
  expect(logWindow([{ raw: `${since}Z data` }], 0, 0)).toBeNull();
  expect(logWindow(lines, 0, 1)).toEqual({ since, until });
  expect(logWindow(lines, 0, 0)).toEqual({ since, until: since });
  expect(logWindow(lines.reverse(), 0, 1)).toBeNull();
  expect(logWindow([{ raw: "--- reconnected ---" }], 0, 0)).toBeNull();
  expect(logWindow(lines, -1, 0)).toBeNull();
  const batch = Array.from({ length: 200 }, (_, i) => ({
    raw: `2026-12-20T12:00:10.${String(i).padStart(9, "0")}Z item`,
  }));
  expect(logWindow(batch, 0, 198)).not.toBeNull();
  expect(logWindow(batch, 0, 199)).toBeNull();
});
test("context is allowlisted, pinned to a registration and bounded to an explicit intent", () => {
  const target = {
    ...pod,
    since,
    until,
    raw: "log-canary",
    spec: { secret: "ignored" },
  };
  const context = normalizeContext(target, "explain-selection", pin);
  expect(context).toEqual({
    target: { ...pod, since, until },
    intent: "explain-selection",
  });
  expect(
    normalizeContext(target, "explain-selection", {
      ...pin,
      generation: "stale",
    }),
  ).toBeNull();
  expect(normalizeContext(target, "investigate", pin)).toBeNull();
  expect(normalizeContext(pod, "explain-selection", pin)).toBeNull();
  expect(
    normalizeContext(
      { ...target, until: "not-a-date" },
      "explain-selection",
      pin,
    ),
  ).toBeNull();
  expect(
    normalizeContext(
      { ...target, until: since, since: until },
      "explain-selection",
      pin,
    ),
  ).toBeNull();
  expect(
    normalizeContext({ ...pod, name: "a/b" }, "investigate", pin),
  ).toBeNull();
  expect(
    normalizeContext({ ...pod, group: "apps" }, "investigate", pin),
  ).toBeNull();
  expect(makeTarget(pin, "secrets", "dev", "api", "uid1")).toBeNull();
  expect(makeTarget(pin, "pods", "dev", "api", "")).toBeNull();
  expect(makeTarget(pin, "pods", "dev", "api", "uid1")).toEqual({
    ...pin,
    group: "core",
    version: "v1",
    resource: "pods",
    namespace: "dev",
    name: "api",
    uid: "uid1",
  });
});
test("context requests never substitute an unapproved agent or generic tool", () => {
  const deployment = makeTarget(pin, "deployments", "dev", "api", "uid1")!;
  const sre = {
    agentId: "sre",
    level: 1,
    tools: ["dependency-graph"],
    fields: ["graph"],
    profile: "balanced",
  };
  const investigate = { intent: "investigate", target: deployment } as const;
  expect(contextRequest(investigate, sre)).toEqual({
    generation: pin.generation,
    tool: "dependency-graph",
    intent: "investigate",
    target: "apps/v1/deployments/dev/api/uid1",
  });
  expect(
    contextRequest(investigate, { ...sre, agentId: "general" }),
  ).toBeNull();
  const logs = {
    intent: "explain-selection",
    target: { ...pod, since, until },
  } as const;
  const reader = {
    ...sre,
    agentId: "reader",
    tools: ["logs"],
    fields: ["logs"],
  };
  expect(contextRequest(logs, sre)).toBeNull();
  expect(contextRequest(logs, reader)).toEqual({
    intent: logs.intent,
    target: "core/v1/pods/dev/api/uid1",
    generation: pin.generation,
    tool: "logs",
    since,
    until,
  });
  expect(contextRequest(logs, { ...reader, profile: "restricted" })).toBeNull();
  const change = { intent: "review-change", target: deployment } as const;
  const reviewer = { ...reader, tools: ["metadata"], fields: ["metadata"] };
  expect(contextRequest(change, reviewer)).toBeNull();
  expect(contextRequest(change, { ...reviewer, level: 2 })?.tool).toBe(
    "metadata",
  );
});

test("infrastructure checks need an explicit matching tool and field", () => {
  expect(makeTarget(pin, "pvcs", "dev", "api", "uid1")?.resource).toBe(
    "persistentvolumeclaims",
  );
  for (const [resource, tool, agentId] of [
    ["services", "connectivity", "networking"],
    ["endpointslices", "connectivity", "networking"],
    ["networkpolicies", "network-policy", "networking"],
    ["persistentvolumeclaims", "volume", "storage"],
  ]) {
    const target = makeTarget(pin, resource, "dev", "api", "uid1")!;
    expect(target).toBeTruthy();
    const request = { intent: "investigate", target } as const;
    const model = {
      agentId,
      tools: [tool],
      fields: ["check"],
      level: 1,
      profile: "restricted",
    };
    expect(contextRequest(request, model)?.tool).toBe(tool);
    expect(contextRequest(request, { ...model, fields: [] })).toBeNull();
    expect(contextRequest(request, { ...model, tools: [] })).toBeNull();
  }
});
