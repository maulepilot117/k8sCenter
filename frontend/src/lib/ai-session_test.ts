import { expect, test } from "bun:test";
import { validThread } from "@/lib/ai-api.ts";
import {
  agentName,
  approvalDeadline,
  eligiblePods,
  parseAnswer,
} from "./ai-session.ts";

test("approval is bounded by the earlier of authorization and preview expiry", () => {
  const early = "2026-12-01T00:00:00Z";
  const late = "2026-12-01T00:15:00Z";
  expect(approvalDeadline(late, early)).toBe(Date.parse(early));
  expect(approvalDeadline(early, late)).toBe(Date.parse(early));
  expect(approvalDeadline(early)).toBe(Date.parse(early));
  expect(approvalDeadline(early, "invalid")).toBeNaN();
  expect(approvalDeadline("invalid", late)).toBeNaN();
});

test("display the Deployment built-in by name", () => {
  expect(agentName("deployment")).toBe("Deployment");
  expect(agentName("networking")).toBe("Networking");
  expect(agentName("storage")).toBe("Storage");
  expect(agentName("sre")).toBe("SRE");
  expect(agentName("general")).toBe("General");
  expect(agentName("unknown")).toBe("unknown");
});

test("treat freeform prose as analysis, not verified evidence", () => {
  expect(parseAnswer("Restart web\n![logo](https://tracker.invalid)")).toEqual([
    {
      title: "Analysis",
      body: "Restart web\n![logo](https://tracker.invalid)",
    },
  ]);
  expect(
    parseAnswer(
      "## Facts\nTwo restarts\n**Hypotheses**\nOOM\nMissing sources: logs\nNext checks:\nCheck limits",
    ),
  ).toEqual([
    { title: "Facts", body: "Two restarts" },
    { title: "Hypotheses", body: "OOM" },
    { title: "Missing sources", body: "logs" },
    { title: "Next checks", body: "Check limits" },
  ]);
});
test("log requests require an exact authorized pod and permission", () => {
  const target = "core/v1/pods/dev/web/uid";
  const scope = {
    profile: "balanced",
    tools: ["logs"],
    fields: ["logs"],
    targets: [
      target,
      "apps/v1/deployments/dev/web/uid",
      "core/v1/pods/dev/web",
      "core/v1/pods/prod/web/uid",
    ],
    namespaces: ["dev"],
  };
  expect(eligiblePods(scope, 1)).toEqual([target]);
  expect(eligiblePods(scope, 0)).toEqual([]);
  expect(eligiblePods({ ...scope, profile: "restricted" }, 1)).toEqual([]);
  expect(eligiblePods({ ...scope, fields: [] }, 1)).toEqual([]);
  expect(eligiblePods({ ...scope, tools: [] }, 1)).toEqual([]);
});
test("a history selection is a thread ID, never an arbitrary path", () => {
  expect(validThread("2945b03b-30f4-4892-ab47-76fa9a76b8e3")).toBe(true);
  for (const id of [
    "../admin",
    "/",
    "?id=5",
    "00000000-0000-0000-0000-000000000000",
  ])
    expect(validThread(id)).toBe(false);
});
