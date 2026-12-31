import { expect, test } from "bun:test";
import { PendingLogs } from "./pending-logs.ts";

test("stalled frames retain the newest lines and account for each eviction", () => {
  const b = new PendingLogs();
  let drops = 0;
  for (let i = 0; i < 25001; i++) drops += b.push(0, String(i));
  const lines = b.drain().get(0)!;
  expect(lines.length).toBe(10000);
  expect(drops).toBe(15001);
  expect(lines[0]).toBe("15001");
  expect(lines.at(-1)).toBe("25000");
  expect(b.drain().size).toBe(0);
});
test("bound text per tab and across tabs, including reconnect markers, and reset on clear", () => {
  const b = new PendingLogs();
  const large = "😃".repeat(1024 * 256);
  for (let i = 0; i < 4; i++) {
    expect(b.push(0, large)).toBe(0);
    expect(b.push(1, large)).toBe(0);
  }
  expect(b.push(2, "a")).toBe(1);
  expect(b.push(0, { raw: "one", html: "marker" })).toBe(1);
  expect(b.push(1, "x".repeat(3 * 1024 * 1024))).toBe(1);
  const rows = b.drain();
  expect(rows.get(0)?.at(-1)).toEqual({ raw: "one", html: "marker" });
  expect(rows.get(1)?.length).toBe(4);
  expect(b.push(2, large)).toBe(0);
  b.clear();
  expect(b.drain().size).toBe(0);
});
