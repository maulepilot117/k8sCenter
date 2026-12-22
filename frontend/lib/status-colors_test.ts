import { expect, test } from "bun:test";
import { conditionVariant, connectionStatusColor } from "./status-colors.ts";

test("each cluster connection status maps to a theme status colour", () => {
  expect(connectionStatusColor("connected")).toBe("var(--success)");
  expect(connectionStatusColor("Degraded")).toBe("var(--warning)");
  expect(connectionStatusColor("disconnected")).toBe("var(--error)");
  expect(connectionStatusColor("error")).toBe("var(--error)");
  expect(connectionStatusColor(undefined)).toBe("var(--text-muted)");
});

test("a condition that reports a problem is healthy when False", () => {
  expect(conditionVariant("Ready", "True")).toBe("ready");
  expect(conditionVariant("Ready", "False")).toBe("failed");
  for (const type of [
    "MemoryPressure",
    "NetworkUnavailable",
    "ReplicaFailure",
    "Failed",
    "Suspended",
  ]) {
    expect(conditionVariant(type, "False")).toBe("ready");
    expect(conditionVariant(type, "True")).toBe("failed");
  }
  expect(conditionVariant("Ready", "Unknown")).toBe("unknown");
});
