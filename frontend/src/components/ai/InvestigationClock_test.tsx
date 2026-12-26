import { expect, test } from "bun:test";
import { deadlineNotice, timeLeft } from "./InvestigationClock.tsx";

test("the countdown uses the absolute deadline and rounds partial seconds up", () => {
  const deadline = Date.parse("2026-01-01T00:10:00Z");
  expect(timeLeft(deadline, deadline - 600000)).toBe("10:00");
  expect(timeLeft(deadline, deadline - 59001)).toBe("1:00");
  expect(timeLeft(deadline, deadline - 1)).toBe("0:01");
  expect(timeLeft(deadline, deadline + 10000)).toBe("0:00");
});

test("deadline messages preserve delivery uncertainty and never reinterpret final results", () => {
  expect(deadlineNotice("uncertain", false)).toBeUndefined();
  expect(deadlineNotice("uncertain", true)).toContain("Check usage");
  expect(deadlineNotice("expired", false)).toContain("expired");
  expect(deadlineNotice("expired", true)).toContain("time limit");
  expect(deadlineNotice("paused", true)).toContain("time limit");
  expect(deadlineNotice("awaiting_consent", true)).toContain(
    "Check the latest thread and usage",
  );
  for (const state of ["complete", "denied", "quota", "canceled"]) {
    expect(deadlineNotice(state, true)).toBeUndefined();
  }
});
