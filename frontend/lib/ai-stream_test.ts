import { afterEach, beforeEach, expect, test } from "bun:test";
import { type AIEvent, followAI } from "./ai-stream.ts";
import { ApiError, setAccessToken } from "./api.ts";
import { useAuth as authSignals } from "./auth.ts";
import { switchCluster } from "./cluster.ts";
import { bytesToBase64url } from "./passkey.ts";

const originalFetch = globalThis.fetch;
const user = authSignals().user;
const alice = {
  id: "alice",
  username: "alice",
  provider: "local",
  roles: [],
  kubernetesUsername: "alice",
  kubernetesGroups: [],
};
const id = "d9728f55-7f42-4551-b118-71110f0f40cd";
const path = `/api/v1/ai/investigations/${id}`;
const jobId = "e14e4fea-391b-4489-ae46-0b55bb542c9d";
const cursor = "a".repeat(64);
const encoder = new TextEncoder();
const first: AIEvent = {
  jobId,
  sequence: 1,
  cursor,
  kind: "state",
  payload: { state: "running" },
};
const second: AIEvent = {
  jobId,
  sequence: 2,
  cursor,
  kind: "delta",
  payload: { text: "東京" },
};
const third: AIEvent = {
  jobId,
  sequence: 3,
  cursor,
  kind: "terminal",
  payload: { state: "complete" },
};
const detail = {
  id,
  jobId,
  state: "running",
  temporary: false,
  agentId: "agent",
  agentRev: 1,
};
const calls: { url: string; init: RequestInit; headers: Headers }[] = [];
const replies: (() => Response)[] = [];
let abort: AbortController;
let sid = 0;
const events: AIEvent[] = [];
function token(session = sid, version = 1) {
  const body = JSON.stringify({
    sub: alice.id,
    provider: alice.provider,
    sid: String(session),
    version,
  });
  return `e30.${bytesToBase64url(encoder.encode(body))}.c2ln`;
}
function line(value: unknown) {
  return `${JSON.stringify(value)}\n`;
}
function segment(...chunks: (Uint8Array | string)[]) {
  return new Response(
    new ReadableStream({
      start(controller) {
        for (const chunk of chunks)
          controller.enqueue(
            typeof chunk === "string" ? encoder.encode(chunk) : chunk,
          );
        controller.close();
      },
    }),
    { headers: { "Content-Type": "application/x-ndjson" } },
  );
}
function done() {
  return new Response(null, { status: 204 });
}
function read(after = 0) {
  return followAI(id, after, abort.signal, (event) => events.push(event));
}
beforeEach(() => {
  setAccessToken(token(++sid));
  user.value = alice;
  switchCluster("remote", "gen1");
  abort = new AbortController();
  events.length = calls.length = replies.length = 0;
  globalThis.fetch = ((url: string, init: RequestInit) => {
    calls.push({ url, init, headers: new Headers(init.headers) });
    const reply = replies.shift();
    if (!reply) throw new Error("Unexpected request");
    return Promise.resolve(reply());
  }) as unknown as typeof fetch;
});
afterEach(() => {
  abort.abort();
  globalThis.fetch = originalFetch;
  user.value = null;
  setAccessToken(null);
  switchCluster("local", "local");
});

test("read only contiguous UTF-8 frames, resume partial bytes, probe even after a terminal", async () => {
  const delta = encoder.encode(line(second));
  const split = delta.indexOf(0xe6) + 1;
  const citation: AIEvent = {
    jobId,
    cursor,
    sequence: 4,
    kind: "citation",
    evidenceIds: ["67f67eb8-7027-4731-99fb-de77bd8f7ad2"],
  };
  const consent: AIEvent = {
    jobId,
    cursor,
    sequence: 5,
    kind: "consent",
    payload: { state: "awaiting_consent" },
  };
  replies.push(
    () => segment(line(first), delta.slice(0, split)),
    () =>
      segment(
        line(first),
        delta.slice(0, split),
        delta.slice(split),
        line(third),
      ),
    () => segment(line(citation) + line(consent)),
    done,
  );
  await read();
  expect(events).toEqual([first, second, third, citation, consent]);
  expect(calls.map((c) => c.url)).toEqual(
    [0, 1, 3, 5].map((n) => `${path}/events?after=${n}`),
  );
  expect(calls.map((c) => c.headers.get("X-AI-Cursor"))).toEqual([
    null,
    cursor,
    cursor,
    cursor,
  ]);
  for (const { headers, init } of calls) {
    expect(init.method).toBe("GET");
    expect(init.cache).toBe("no-store");
    expect(headers.get("Authorization")).toBe(`Bearer ${token()}`);
    expect(headers.get("X-Cluster-ID")).toBe("remote");
  }
});

for (const [condition, response] of [
  ["gap", () => segment(line(third))],
  ["rotated job", () => segment(line({ ...second, jobId: id }))],
  [
    "rotated cursor",
    () => segment(line({ ...second, cursor: "b".repeat(64) })),
  ],
  [
    "expired cursor",
    () =>
      Response.json({ error: { reason: "cursor_expired" } }, { status: 409 }),
  ],
] as const) {
  test(`${condition} replaces stale state with newly authorized detail`, async () => {
    replies.push(
      () => segment(line(first)),
      response,
      () => Response.json({ data: detail }),
    );
    await expect(read()).rejects.toMatchObject({
      name: "AICursorExpired",
      detail,
    });
    expect(events).toEqual([first]);
    expect(calls[2].url).toBe(path);
    expect(calls[2].init.cache).toBe("no-store");
    expect(calls[2].headers.has("X-AI-Cursor")).toBeFalse();
  });
}

test("404 after disconnect is final, even during gap recovery", async () => {
  const hidden = () => new Response("{}", { status: 404 });
  replies.push(() => segment(line(first)), hidden);
  await expect(read()).rejects.toMatchObject({ status: 404 });
  replies.push(() => segment(line(third)), hidden);
  await expect(read()).rejects.toMatchObject({ status: 404 });
  expect(calls).toHaveLength(4);
  expect(events).toEqual([first]);
});

test("a cursor can resume across calls only in its original registration and session", async () => {
  replies.push(() => segment(line(first)), done, done);
  await read();
  await read(1);
  expect(calls[2].headers.get("X-AI-Cursor")).toBe(cursor);
  for (const change of [
    () => switchCluster("remote", "gen2"),
    () => {
      switchCluster("remote", "gen1");
      setAccessToken(token(++sid));
    },
  ]) {
    change();
    replies.push(() => Response.json({ data: detail }));
    await expect(read(1)).rejects.toMatchObject({
      name: "AICursorExpired",
      detail,
    });
    expect(calls.at(-1)?.url).toBe(path);
    expect(calls.at(-1)?.headers.has("X-AI-Cursor")).toBeFalse();
  }
});

test("a bare offset never follows a handoff into a different job", async () => {
  const next = { ...first, jobId: id, cursor: "b".repeat(64) };
  replies.push(
    () => segment(line(first)),
    done,
    () => segment(line(next)),
    done,
    () => Response.json({ data: { ...detail, jobId: id } }),
    done,
  );
  await read();
  await read();
  await expect(read(1)).rejects.toMatchObject({ name: "AICursorExpired" });
  expect(calls[4].url).toBe(path);
  await followAI(id, 1, abort.signal, () => {}, next.cursor);
  expect(calls[5].headers.get("X-AI-Cursor")).toBe(next.cursor);
});

test("a subscriber cannot skip unseen events by supplying a larger offset", async () => {
  replies.push(
    () => segment(line(first)),
    done,
    () => Response.json({ data: detail }),
  );
  await read();
  await expect(read(2)).rejects.toMatchObject({ name: "AICursorExpired" });
  expect(calls[2].url).toBe(path);
});

for (const [name, change] of [
  ["abort", () => abort.abort()],
  [
    "account",
    () => {
      user.value = { ...alice, id: "bob" };
    },
  ],
  ["sign out", () => setAccessToken(null)],
  ["new session", () => setAccessToken(token(++sid))],
  ["registration", () => switchCluster("remote", "gen2")],
  ["cluster", () => switchCluster("other", "gen1")],
] as const) {
  test(`${name} cancels a blocked body without waiting for another byte`, async () => {
    let cancelled = false;
    const started = Promise.withResolvers<void>();
    replies.push(
      () =>
        new Response(
          new ReadableStream({
            start(c) {
              c.enqueue(encoder.encode(line(first)));
            },
            cancel() {
              cancelled = true;
            },
          }),
          { headers: { "Content-Type": "application/x-ndjson" } },
        ),
    );
    const reading = followAI(id, 0, abort.signal, () => started.resolve());
    await started.promise;
    change();
    await expect(reading).rejects.toMatchObject({ name: "AbortError" });
    expect(cancelled).toBeTrue();
    expect(calls[0].init.signal?.aborted).toBeTrue();
    expect(calls).toHaveLength(1);
  }, 1000);
}

test("a refresh retries the same session but never replays under a new session", async () => {
  const unauthorized = () => new Response("{}", { status: 401 });
  replies.push(
    () => segment(line(first)),
    unauthorized,
    () => Response.json({ data: { accessToken: token(sid, 2) } }),
    done,
    unauthorized,
    () => Response.json({ data: { accessToken: token(++sid) } }),
  );
  await read();
  expect(calls[3].headers.get("Authorization")).toBe(`Bearer ${token(sid, 2)}`);
  expect(calls[3].headers.get("X-AI-Cursor")).toBe(cursor);
  await expect(read(1)).rejects.toMatchObject({ name: "AbortError" });
  expect(calls).toHaveLength(6);
});

test("reject oversized or invalid frames without emitting or retrying", async () => {
  for (const bad of [
    "x".repeat(100 * 1024 + 1),
    line({ ...first, sequence: 0 }),
    line({ ...first, cursor: "bad" }),
    line({ ...first, kind: "delta" }),
    line({ ...first, kind: "citation" }),
    line({ ...first, kind: "consent" }),
    "not-json\n",
  ]) {
    replies.push(() => segment(bad));
    await expect(read()).rejects.toThrow("Invalid AI event");
  }
  expect(events).toHaveLength(0);
});

for (const [status, cancel] of [
  [503, false],
  [409, false],
  [503, true],
] as const) {
  test(`consumer ${status} propagates without acknowledging the failed event (abort=${cancel})`, async () => {
    const failure = new ApiError(status, status, "consumer", {
      error: { reason: status === 409 ? "cursor_expired" : "unavailable" },
    });
    replies.push(() => segment(line(first), line(second)));
    const reading = followAI(id, 0, abort.signal, (event) => {
      if (event.sequence === 2) {
        if (cancel) abort.abort();
        throw failure;
      }
    });
    await expect(reading).rejects.toBe(failure);
    expect(calls).toHaveLength(1);

    abort = new AbortController();
    replies.push(
      () => Response.json({ data: detail }),
      () => segment(line(second)),
      done,
    );
    await expect(read(2)).rejects.toMatchObject({ name: "AICursorExpired" });
    expect(calls[1].url).toBe(path);
    await read(1);
    expect(events).toEqual([second]);
  });
}

test("consumer edits cannot change the acknowledged position or job binding", async () => {
  replies.push(
    () => segment(line(first)),
    () => segment(line(second)),
    done,
  );
  await followAI(id, 0, abort.signal, (event) => {
    events.push({ ...event });
    event.sequence = 42;
    event.jobId = id;
    event.cursor = "b".repeat(64);
  });
  expect(events).toEqual([first, second]);
  expect(calls[1].url).toBe(`${path}/events?after=1`);
  expect(calls[1].headers.get("X-AI-Cursor")).toBe(cursor);
});

test("retry transport failures with a bound, never retry a consumer failure", async () => {
  const disconnected = () => {
    throw new TypeError("disconnected");
  };
  replies.push(
    () => segment(line(first)),
    disconnected,
    () => segment(line(second)),
    done,
  );
  await read();
  expect(events).toEqual([first, second]);
  expect(calls[2].url).toBe(`${path}/events?after=1`);
  replies.push(() => segment(line(first)));
  await expect(
    followAI(id, 0, abort.signal, () => {
      throw new TypeError("UI stopped");
    }),
  ).rejects.toThrow("UI stopped");
  replies.push(...Array(8).fill(disconnected));
  await expect(read()).rejects.toThrow("disconnected");
  expect(replies.length).toBeGreaterThan(0);
});
