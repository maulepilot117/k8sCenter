import { expect, test } from "bun:test";
import { byRevision, firstBy } from "./first-by.ts";

test("the first matching ID wins, including duplicate operation rows", () => {
  const rows = [
    { operationId: "b", status: "healthy" },
    { operationId: "a", status: "checking" },
    { operationId: "b", status: "failed" },
  ];
  const index = firstBy(rows, (row) => row.operationId);
  expect(index.get("a")).toBe(rows[1]);
  expect(index.get("b")).toBe(rows[0]);
  expect(index.get("missing")).toBeUndefined();
  expect(firstBy(rows.slice(2), (row) => row.operationId).get("b")).toBe(
    rows[2],
  );
});

test("grant indexes match both ID and revision and keep the first duplicate", () => {
  const rows = [
    { id: "a", revision: 2 },
    { id: "a", revision: 1 },
    { id: "a", revision: 2 },
    { id: "b", revision: 1 },
  ];
  const index = byRevision(rows);
  expect(index.get("a")?.get(2)).toBe(rows[0]);
  expect(index.get("a")?.get(1)).toBe(rows[1]);
  expect(index.get("b")?.get(2)).toBeUndefined();
  expect(byRevision(rows.slice(2)).get("a")?.get(2)).toBe(rows[2]);
});
