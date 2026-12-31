import { expect, test } from "bun:test";
import { applyWatchBatch } from "./watch-batch.ts";

function row(uid: string, v = 0) {
  return { metadata: { name: uid, uid, creationTimestamp: "" }, v };
}
test("ordered watch changes preserve unloaded rows, duplicate adds and delete/recreate order", () => {
  const a = row("a"),
    b = row("b"),
    c = row("c"),
    edited = row("a", 2),
    d = row("d");
  const out = applyWatchBatch(
    [a, b],
    [
      { eventType: "MODIFIED", object: row("c", 1) },
      { eventType: "MODIFIED", object: row("a", 1) },
      { eventType: "ADDED", object: c },
      { eventType: "DELETED", object: a },
      { eventType: "ADDED", object: d },
      { eventType: "ADDED", object: a },
      { eventType: "MODIFIED", object: edited },
      { eventType: "ADDED", object: row("a", 3) },
      { eventType: "DELETED", object: null },
    ],
  );
  expect(out).toEqual([b, c, d, edited]);
  expect(out[0]).toBe(b);
});
test("a modification burst visits existing rows once and leaves the original intact", () => {
  let scans = 0;
  const r = row("a");
  Object.defineProperty(r.metadata, "uid", {
    get() {
      scans++;
      return "a";
    },
  });
  const rows = [r, row("b")];
  const events = Array.from({ length: 100 }, (_, i) => ({
    eventType: "MODIFIED",
    object: row("a", i),
  }));
  expect(applyWatchBatch(rows, events)[0]).toBe(events[99].object);
  expect(rows[0]).toBe(r);
  expect(scans).toBe(1);
});

test("seeded mixed watch batches agree with ordered single-event reduction", () => {
  let seed = 19;
  const rand = () => {
    seed = (Math.imul(1664525, seed) + 1013904223) >>> 0;
    return seed;
  };
  for (let i = 0; i < 100; i++) {
    const initial = [row("0"), row("1"), row("2")];
    let want = initial;
    const events = Array.from({ length: 100 }, (_, v) => ({
      eventType: ["MODIFIED", "ADDED", "DELETED"][rand() % 3],
      object: row(String(rand() % 9), v),
    }));
    for (const { eventType, object } of events) {
      const id = object.metadata.uid;
      if (eventType === "MODIFIED")
        want = want.map((r) => (r.metadata.uid === id ? object : r));
      if (eventType === "DELETED")
        want = want.filter((r) => r.metadata.uid !== id);
      if (eventType === "ADDED" && !want.some((r) => r.metadata.uid === id))
        want = [...want, object];
    }
    expect(applyWatchBatch(initial, events)).toEqual(want);
  }
});
