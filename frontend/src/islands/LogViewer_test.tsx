import { afterAll, afterEach, beforeEach, expect, jest, test } from "bun:test";
import { refreshSession, setAccessToken } from "@/lib/api.ts";
import {
  selectedCluster,
  selectedClusterGeneration,
} from "@/src/lib/cluster.ts";
import { act, fireEvent, render, setupDom } from "@/src/test-utils/render.tsx";

/**
 * The live log viewer resumes a tail that ends with a retryable reason, on
 * the cluster it opened on, and names that cluster. Bun's own fetch and
 * WebSocket are captured before happy-dom replaces them and put back in
 * afterAll.
 */
const bunFetch = globalThis.fetch;
const bunWebSocket = globalThis.WebSocket;
setupDom({ browser: true });

const { default: LogViewer } = await import("./LogViewer.tsx");

/** Records what the island sends; opening is driven by the test. */
class FakeWebSocket {
  static OPEN = 1;
  static CONNECTING = 0;
  static instances: FakeWebSocket[] = [];
  readyState = 0;
  sent: unknown[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((e: { data: string }) => void) | null = null;
  onclose: (() => void) | null = null;
  onerror: (() => void) | null = null;
  constructor(public url: string) {
    FakeWebSocket.instances.push(this);
  }
  closed = false;
  send(data: string) {
    this.sent.push(JSON.parse(data));
  }
  /** Records the close; a test fires onclose itself, as a browser would later. */
  close() {
    this.closed = true;
    this.readyState = 3;
  }
}

const REMOTE = "c-remote";
const REMOTE_GENERATION = "2026-10-01T00:00:00Z";

const realRaf = globalThis.requestAnimationFrame;
const realCancelRaf = globalThis.cancelAnimationFrame;
let host: HTMLElement | null = null;
let unmountViewer: (() => void) | null = null;
let refreshCalls = 0;
/** When set, a session refresh waits for it before answering. */
let refreshGate: Promise<void> | null = null;
/** Animation frames requested and neither run nor cancelled yet. */
const pendingFrames = new Map<unknown, FrameRequestCallback>();

function json(data: unknown): Response {
  return new Response(JSON.stringify({ data }), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  });
}

beforeEach(() => {
  FakeWebSocket.instances = [];
  globalThis.WebSocket = FakeWebSocket as unknown as typeof WebSocket;
  // The viewer batches lines once per animation frame. A timer-backed frame
  // lets the fake timers drive the flush.
  pendingFrames.clear();
  globalThis.requestAnimationFrame = ((cb: FrameRequestCallback) => {
    const id = setTimeout(() => {
      pendingFrames.delete(id);
      cb(0);
    }, 16);
    pendingFrames.set(id, cb);
    return id;
  }) as unknown as typeof requestAnimationFrame;
  globalThis.cancelAnimationFrame = ((id: number) => {
    pendingFrames.delete(id);
    clearTimeout(id);
  }) as unknown as typeof cancelAnimationFrame;
  refreshCalls = 0;
  refreshGate = null;
  globalThis.fetch = (async (input: string | URL | Request) => {
    const url = String(input);
    if (url.includes("/auth/refresh")) {
      refreshCalls++;
      if (refreshGate) await refreshGate;
      return json({ accessToken: "fresh-token" });
    }
    if (url.includes(`/v1/clusters/${REMOTE}`)) {
      return json({ id: REMOTE, name: "prod-east" });
    }
    return json([]);
  }) as unknown as typeof globalThis.fetch;
  setAccessToken("test-token");
});

afterEach(() => {
  act(() => unmountViewer?.());
  unmountViewer = null;
  host = null;
  globalThis.requestAnimationFrame = realRaf;
  globalThis.cancelAnimationFrame = realCancelRaf;
  setAccessToken(null);
  selectedCluster.value = "local";
  selectedClusterGeneration.value = "local";
});

afterAll(() => {
  globalThis.fetch = bunFetch;
  globalThis.WebSocket = bunWebSocket;
});

const settle = () =>
  act(async () => {
    for (let i = 0; i < 20; i++) await Promise.resolve();
  });

function latestSocket(): FakeWebSocket {
  return FakeWebSocket.instances.at(-1) as FakeWebSocket;
}

/** Mounts the viewer and opens its first socket. */
function mountViewer(containers: string[] = ["app"]): FakeWebSocket {
  const result = render(
    <LogViewer namespace="default" pod="web-1" containers={containers} />,
  );
  host = result.container as HTMLElement;
  unmountViewer = result.unmount;
  const ws = latestSocket();
  act(() => ws.onopen?.());
  return ws;
}

function deliver(ws: FakeWebSocket, frame: Record<string, unknown>) {
  act(() => ws.onmessage?.({ data: JSON.stringify(frame) }));
}

/** Delivers log lines and lets the viewer's frame-batched flush run. */
async function deliverLines(ws: FakeWebSocket, lines: string[]) {
  for (const data of lines) deliver(ws, { type: "log", data });
  jest.advanceTimersByTime(50);
  await settle();
}

/** Waits out the backoff and opens the socket it starts. */
async function reconnectAfter(ms: number): Promise<FakeWebSocket> {
  const before = FakeWebSocket.instances.length;
  jest.advanceTimersByTime(ms - 1);
  await settle();
  expect(FakeWebSocket.instances.length).toBe(before);
  jest.advanceTimersByTime(1);
  await settle();
  expect(FakeWebSocket.instances.length).toBe(before + 1);
  const ws = latestSocket();
  act(() => ws.onopen?.());
  return ws;
}

function shownLines(): string[] {
  const text = host?.querySelector("pre")?.textContent ?? "";
  return text.split("\n").filter((l) => l !== "");
}

function reconnectButton(): HTMLButtonElement | undefined {
  return Array.from(host?.querySelectorAll("button") ?? []).find(
    (b) => b.textContent === "Reconnect",
  );
}

test("an expired token is refreshed and the tail resumes on the cluster it opened on", async () => {
  selectedCluster.value = REMOTE;
  selectedClusterGeneration.value = REMOTE_GENERATION;
  jest.useFakeTimers();
  try {
    const first = mountViewer();
    expect(first.sent[0]).toEqual({
      type: "auth",
      token: "test-token",
      clusterId: REMOTE,
      generation: REMOTE_GENERATION,
    });
    deliver(first, { type: "subscribed" });

    // The stored selection moves on; the open tail must not follow it.
    selectedCluster.value = "c-other";
    selectedClusterGeneration.value = "2026-10-02T00:00:00Z";
    deliver(first, { type: "error", reason: "token_expired", retryable: true });
    expect(host?.textContent).toContain("Reconnecting...");

    const second = await reconnectAfter(2_000);
    expect(second.sent[0]).toEqual({
      type: "auth",
      token: "fresh-token",
      clusterId: REMOTE,
      generation: REMOTE_GENERATION,
    });
    deliver(second, { type: "subscribed" });
    expect(host?.textContent).toContain("Streaming");
  } finally {
    jest.useRealTimers();
  }
});

test("a non-retryable end shows its copy and does not reconnect", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    deliver(ws, {
      type: "error",
      reason: "cluster_removed",
      message: "server wording",
    });
    expect(host?.textContent).toContain("removed from k8sCenter");
    expect(host?.textContent).not.toContain("server wording");
    const before = FakeWebSocket.instances.length;
    jest.advanceTimersByTime(30_000);
    await settle();
    expect(FakeWebSocket.instances.length).toBe(before);
    expect(reconnectButton()).toBeDefined();
  } finally {
    jest.useRealTimers();
  }
});

test("three failed tries stop and show the end, and Reconnect starts over", async () => {
  jest.useFakeTimers();
  try {
    let ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    const end = { type: "error", reason: "server_restarting", retryable: true };
    deliver(ws, end);
    for (const delay of [2_000, 5_000, 10_000]) {
      ws = await reconnectAfter(delay);
      deliver(ws, end);
    }
    const before = FakeWebSocket.instances.length;
    jest.advanceTimersByTime(30_000);
    await settle();
    expect(FakeWebSocket.instances.length).toBe(before);
    expect(host?.textContent).toContain("could not reconnect");
    expect(host?.textContent).not.toContain("Reconnecting...");

    const button = reconnectButton();
    expect(button).toBeDefined();
    act(() => button?.click());
    expect(FakeWebSocket.instances.length).toBe(before + 1);
    ws = latestSocket();
    act(() => ws.onopen?.());
    // A fresh set of tries: the next end waits the first delay.
    deliver(ws, end);
    await reconnectAfter(2_000);
  } finally {
    jest.useRealTimers();
  }
});

test("a resume skips the replayed lines and marks the join once", async () => {
  jest.useFakeTimers();
  try {
    const first = mountViewer();
    deliver(first, { type: "subscribed" });
    const shown = [
      "2026-11-03T15:00:01Z one",
      "2026-11-03T15:00:02.25Z two",
      "2026-11-03T15:00:02.5Z three",
    ];
    await deliverLines(first, shown);
    expect(shownLines()).toEqual(shown);

    deliver(first, {
      type: "error",
      reason: "server_restarting",
      retryable: true,
    });
    const second = await reconnectAfter(2_000);
    deliver(second, { type: "subscribed" });
    // The resumed tail replays its last lines, then continues.
    await deliverLines(second, [...shown, "2026-11-03T15:00:03Z four"]);

    expect(shownLines()).toEqual([
      ...shown,
      "--- reconnected ---",
      "2026-11-03T15:00:03Z four",
    ]);
  } finally {
    jest.useRealTimers();
  }
});

test("a resume whose socket closes before subscribing counts as a failed try", async () => {
  jest.useFakeTimers();
  try {
    let ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    deliver(ws, {
      type: "error",
      reason: "server_restarting",
      retryable: true,
    });
    // The backend is still down: the proxy closes each resumed socket
    // before the stream subscribes, with no end frame.
    for (const delay of [2_000, 5_000, 10_000]) {
      ws = await reconnectAfter(delay);
      expect(host?.textContent).toContain("Reconnecting...");
      act(() => ws.onerror?.());
      act(() => ws.onclose?.());
    }
    const before = FakeWebSocket.instances.length;
    jest.advanceTimersByTime(30_000);
    await settle();
    expect(FakeWebSocket.instances.length).toBe(before);
    expect(host?.textContent).toContain("could not reconnect");
    expect(host?.textContent).not.toContain("Reconnecting...");
    expect(host?.textContent).not.toContain("WebSocket connection failed");
    expect(reconnectButton()).toBeDefined();
    // Only an expired token refreshes the session.
    expect(refreshCalls).toBe(0);
  } finally {
    jest.useRealTimers();
  }
});

test("a resume refused without a reason shows the refusal and Reconnect", async () => {
  jest.useFakeTimers();
  try {
    const first = mountViewer();
    deliver(first, { type: "subscribed" });
    deliver(first, {
      type: "error",
      reason: "server_restarting",
      retryable: true,
    });
    const second = await reconnectAfter(2_000);
    deliver(second, { type: "error", message: "invalid token" });
    act(() => second.onclose?.());
    const before = FakeWebSocket.instances.length;
    jest.advanceTimersByTime(30_000);
    await settle();
    expect(FakeWebSocket.instances.length).toBe(before);
    expect(host?.textContent).toContain("invalid token");
    expect(host?.textContent).not.toContain("Reconnecting...");
    expect(reconnectButton()).toBeDefined();
  } finally {
    jest.useRealTimers();
  }
});

test("a resume waiting on a session refresh opens nothing once the viewer is gone", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    let release: () => void = () => {};
    refreshGate = new Promise((r) => {
      release = r;
    });
    deliver(ws, { type: "error", reason: "token_expired", retryable: true });
    jest.advanceTimersByTime(2_000);
    await settle();
    expect(refreshCalls).toBe(1);

    const before = FakeWebSocket.instances.length;
    act(() => unmountViewer?.());
    unmountViewer = null;
    release();
    await settle();
    expect(FakeWebSocket.instances.length).toBe(before);
  } finally {
    jest.useRealTimers();
  }
});

test("a replaced socket's late events leave the resumed tail alone", async () => {
  jest.useFakeTimers();
  try {
    const first = mountViewer();
    deliver(first, { type: "subscribed" });
    deliver(first, {
      type: "error",
      reason: "server_restarting",
      retryable: true,
    });
    expect(first.closed).toBe(true);
    const second = await reconnectAfter(2_000);
    deliver(second, { type: "subscribed" });

    // The old socket's close and stray frames arrive after the swap.
    act(() => first.onerror?.());
    act(() => first.onclose?.());
    deliver(first, { type: "error", reason: "cluster_removed" });
    await deliverLines(first, ["2026-11-03T15:00:09Z stray"]);
    expect(host?.textContent).toContain("Streaming");
    expect(host?.textContent).not.toContain("WebSocket connection failed");
    expect(host?.textContent).not.toContain("removed from k8sCenter");
    expect(shownLines()).not.toContain("2026-11-03T15:00:09Z stray");

    // The tab still holds its new socket, so a later end on it resumes.
    deliver(second, {
      type: "error",
      reason: "server_restarting",
      retryable: true,
    });
    expect(second.closed).toBe(true);
    await reconnectAfter(2_000);
  } finally {
    jest.useRealTimers();
  }
});

test("the badge names the local cluster", async () => {
  mountViewer();
  await settle();
  expect(
    host?.querySelector('[data-testid="session-cluster-badge"]')?.textContent,
  ).toBe("On the local cluster");
});

test("the badge names a remote cluster by its registered name", async () => {
  selectedCluster.value = REMOTE;
  selectedClusterGeneration.value = REMOTE_GENERATION;
  mountViewer();
  await settle();
  await act(() => new Promise((r) => setTimeout(r, 0)));
  expect(
    host?.querySelector('[data-testid="session-cluster-badge"]')?.textContent,
  ).toBe("On prod-east");
});

test("toggling Previous drops the old stream's unflushed and late lines", async () => {
  jest.useFakeTimers();
  try {
    const first = mountViewer();
    deliver(first, { type: "subscribed" });
    deliver(first, { type: "log", data: "buffered current line" });

    const box = host?.querySelector(
      'input[type="checkbox"]',
    ) as HTMLInputElement;
    // Outside act(): a browser runs the effect cleanup (which also closes
    // sockets) only after the next frame, so the handler itself must stop
    // the old stream. A checkbox toggles through click, which React listens to.
    box.click();
    expect(first.closed).toBe(true);
    first.onmessage?.({
      data: JSON.stringify({ type: "log", data: "late current line" }),
    });
    jest.advanceTimersByTime(50);
    await settle();

    expect(host?.textContent).not.toContain("current line");
  } finally {
    jest.useRealTimers();
  }
});

test("Previous on a container that never restarted shows the refusal alone", async () => {
  jest.useFakeTimers();
  try {
    const first = mountViewer();
    deliver(first, { type: "subscribed" });
    await deliverLines(first, ["current line 1", "current line 2"]);
    expect(shownLines()).toEqual(["current line 1", "current line 2"]);

    const box = host?.querySelector(
      'input[type="checkbox"]',
    ) as HTMLInputElement;
    act(() => box.click());
    await settle();

    const second = latestSocket();
    expect(second).not.toBe(first);
    act(() => second.onopen?.());
    expect(second.sent.at(-1)).toMatchObject({ previous: true });
    deliver(second, { type: "subscribed" });
    deliver(second, {
      type: "error",
      message: "this container has no previous instance: it has not restarted",
    });
    await settle();

    expect(host?.textContent).toContain("no previous instance");
    expect(host?.textContent).not.toContain("current line");
  } finally {
    jest.useRealTimers();
  }
});

test("a tail opened during the startup refresh authenticates once it lands", async () => {
  setAccessToken(null);
  let release = () => {};
  refreshGate = new Promise<void>((resolve) => {
    release = resolve;
  });
  const boot = refreshSession();

  const ws = mountViewer();
  await settle();
  expect(ws.sent).toEqual([]);

  release();
  await boot;
  await settle();
  expect(ws.sent[0]).toMatchObject({ type: "auth", token: "fresh-token" });
  expect(host?.textContent).not.toContain("Not authenticated");
});

/** Gives the log pane a scrollable size; happy-dom does no layout. */
function sizePane(pre: HTMLPreElement) {
  Object.defineProperty(pre, "scrollHeight", {
    configurable: true,
    value: 1000,
  });
  Object.defineProperty(pre, "clientHeight", {
    configurable: true,
    value: 100,
  });
}

function pane(): HTMLPreElement {
  return host?.querySelector("pre") as HTMLPreElement;
}

function resumeButton(): HTMLButtonElement | undefined {
  return Array.from(document.querySelectorAll("button")).find(
    (b) => b.textContent === "Resume auto-scroll",
  );
}

test("lines received within one frame all appear once the frame flushes", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    deliver(ws, { type: "log", data: "alpha" });
    deliver(ws, { type: "log", data: "beta" });
    deliver(ws, { type: "log", data: "gamma" });
    expect(shownLines()).not.toContain("alpha");
    expect(pendingFrames.size).toBe(1);

    jest.advanceTimersByTime(16);
    await settle();
    expect(shownLines()).toEqual(["alpha", "beta", "gamma"]);
    expect(host?.textContent).toContain("3 lines");

    // Lines arriving after the flush start a new frame and are kept too.
    deliver(ws, { type: "log", data: "delta" });
    jest.advanceTimersByTime(16);
    await settle();
    expect(shownLines()).toEqual(["alpha", "beta", "gamma", "delta"]);
  } finally {
    jest.useRealTimers();
  }
});

test("switching container closes the old socket and opens one for the new container", async () => {
  jest.useFakeTimers();
  try {
    const first = mountViewer(["app", "sidecar"]);
    expect(first.url).toEndWith("/logs/default/web-1/app");
    deliver(first, { type: "subscribed" });

    const tab = Array.from(host?.querySelectorAll("button") ?? []).find(
      (b) => b.textContent === "sidecar",
    );
    act(() => tab?.click());
    await settle();

    expect(first.closed).toBe(true);
    expect(FakeWebSocket.instances.length).toBe(2);
    expect(latestSocket().url).toEndWith("/logs/default/web-1/sidecar");
    // The closed socket's late frames no longer reach the viewer.
    await deliverLines(first, ["late line"]);
    expect(host?.textContent).not.toContain("late line");
  } finally {
    jest.useRealTimers();
  }
});

test("unmounting closes the socket and cancels the pending frame", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    deliver(ws, { type: "log", data: "buffered" });
    expect(pendingFrames.size).toBe(1);

    act(() => unmountViewer?.());
    unmountViewer = null;

    expect(ws.closed).toBe(true);
    expect(pendingFrames.size).toBe(0);
    const before = FakeWebSocket.instances.length;
    jest.advanceTimersByTime(30_000);
    await settle();
    expect(FakeWebSocket.instances.length).toBe(before);
  } finally {
    jest.useRealTimers();
  }
});

test("new lines scroll the pane to the bottom while following", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    sizePane(pane());
    await deliverLines(ws, ["one", "two"]);
    expect(pane().scrollTop).toBe(1000);
    expect(resumeButton()).toBeUndefined();
  } finally {
    jest.useRealTimers();
  }
});

test("scrolling up pauses follow: lines keep arriving and the position holds", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    sizePane(pane());
    await deliverLines(ws, ["one"]);

    pane().scrollTop = 200;
    act(() => {
      fireEvent.scroll(pane());
    });
    await settle();
    expect(resumeButton()).toBeDefined();

    await deliverLines(ws, ["two", "three"]);
    expect(shownLines()).toEqual(["one", "two", "three"]);
    expect(pane().scrollTop).toBe(200);

    act(() => resumeButton()?.click());
    await settle();
    expect(pane().scrollTop).toBe(1000);
    expect(resumeButton()).toBeUndefined();
  } finally {
    jest.useRealTimers();
  }
});

test("pausing between a line's arrival and its frame still holds the position", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    sizePane(pane());
    await deliverLines(ws, ["one"]);

    // The frame for "two" is already scheduled when the reader scrolls up.
    deliver(ws, { type: "log", data: "two" });
    pane().scrollTop = 200;
    act(() => {
      fireEvent.scroll(pane());
    });
    jest.advanceTimersByTime(50);
    await settle();

    expect(shownLines()).toEqual(["one", "two"]);
    expect(pane().scrollTop).toBe(200);
  } finally {
    jest.useRealTimers();
  }
});

test("switching to snapshot mode closes the stream and ignores its late lines", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    const snapshot = Array.from(host?.querySelectorAll("button") ?? []).find(
      (b) => b.textContent === "Snapshot",
    );
    act(() => snapshot?.click());
    await settle();
    expect(ws.closed).toBe(true);
    await deliverLines(ws, ["late line"]);
    expect(host?.textContent).not.toContain("late line");
  } finally {
    jest.useRealTimers();
  }
});

test("a stalled frame reports both server and local losses while retaining the tail", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    deliver(ws, { type: "dropped", count: 3 });
    await deliverLines(ws, [
      "x".repeat(2 * 1024 * 1024 + 1),
      "still streaming",
    ]);
    expect(host?.textContent).toContain("4 dropped");
    expect(host?.textContent).toContain("still streaming");
  } finally {
    jest.useRealTimers();
  }
});

test("split logs expose both local and server drops on the secondary pane", async () => {
  jest.useFakeTimers();
  try {
    const primary = mountViewer(["app", "sidecar"]);
    deliver(primary, { type: "subscribed" });
    const split = [...host!.querySelectorAll("label")]
      .find((el) => el.textContent?.includes("Split view"))!
      .querySelector("input")!;
    fireEvent.click(split);
    const secondary = latestSocket();
    expect(secondary).not.toBe(primary);
    act(() => secondary.onopen?.());
    deliver(secondary, { type: "subscribed" });
    deliver(secondary, { type: "dropped", count: 5 });
    await deliverLines(secondary, ["x".repeat(2 * 1024 * 1024 + 1), "tail"]);
    expect(host?.textContent).toContain("tail");
    expect(host?.textContent).toContain("6 dropped");
  } finally {
    jest.useRealTimers();
  }
});
test("selecting the secondary container keeps the two panes distinct", async () => {
  const primary = mountViewer(["app", "sidecar"]);
  deliver(primary, { type: "subscribed" });
  const split = [...host!.querySelectorAll("label")]
    .find((el) => el.textContent?.includes("Split view"))!
    .querySelector("input")!;
  fireEvent.click(split);
  fireEvent.click(
    [...host!.querySelectorAll("button")].find(
      (el) => el.textContent?.trim() === "sidecar",
    )!,
  );
  const labels = [...host!.querySelectorAll("pre")].map((el) =>
    el.previousElementSibling?.textContent?.trim(),
  );
  expect(labels).toEqual(["sidecar", "app"]);
});

test("two snapshot panes remain independent and use the original log cluster", async () => {
  const reqs: string[] = [];
  mountViewer(["app", "sidecar"]);
  const split = [...host!.querySelectorAll("label")]
    .find((el) => el.textContent?.includes("Split view"))!
    .querySelector("input")!;
  fireEvent.click(split);
  selectedCluster.value = REMOTE;
  selectedClusterGeneration.value = REMOTE_GENERATION;
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const url = new URL(String(input), "http://localhost");
    if (!url.pathname.endsWith("/logs")) return json([]);
    reqs.push(new Headers(init?.headers).get("X-Cluster-ID") ?? "");
    return json({ lines: ["snapshot-" + url.searchParams.get("container")] });
  }) as typeof fetch;
  fireEvent.click(
    [...host!.querySelectorAll("button")].find(
      (el) => el.textContent?.trim() === "Snapshot",
    )!,
  );
  await settle();
  expect(reqs).toEqual(["local", "local"]);
  expect(host?.textContent).toContain("snapshot-app");
  expect(host?.textContent).toContain("snapshot-sidecar");
});

test("stream segments retain stable nodes, inert markup, and exact search matches across boundaries", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    await deliverLines(
      ws,
      Array.from({ length: 270 }, (_, i) =>
        i === 127 || i === 128 ? "<img src=x> needle" : "line " + i,
      ),
    );
    const first = host?.querySelector("[data-log-segment]");
    expect(first).toBeTruthy();
    await deliverLines(ws, ["tail"]);
    expect(host?.querySelector("[data-log-segment]")).toBe(first);
    expect(host?.querySelector("pre img")).toBeNull();
    expect(shownLines()).toHaveLength(271);
    const search = host?.querySelector(
      '[placeholder="Search logs..."]',
    ) as HTMLInputElement;
    act(() => {
      fireEvent.input(search, { target: { value: "needle" } });
    });
    await settle();
    expect(shownLines()).toEqual(["<img src=x> needle", "<img src=x> needle"]);
    expect(host?.querySelectorAll("pre mark")).toHaveLength(2);
  } finally {
    jest.useRealTimers();
  }
});
test("the retained tail evicts exactly the oldest lines and preserves untouched chunks", async () => {
  const { appendLogChunks } = await import("./LogViewer.tsx");
  const lines = Array.from({ length: 10004 }, (_, i) => ({
    raw: String(i),
    html: String(i),
  }));
  const before = appendLogChunks([], lines.slice(0, 10000));
  const after = appendLogChunks(before, lines.slice(10000));
  expect(after[1]).toBe(before[1]);
  expect(after.flatMap((c) => c.lines)).toEqual(lines.slice(4));
});

test("returning to a stalled viewer flushes its tail and losses just once", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer();
    deliver(ws, { type: "subscribed" });
    deliver(ws, { type: "dropped", count: 3 });
    deliver(ws, { type: "log", data: "x".repeat(2 * 1024 * 1024 + 1) });
    deliver(ws, { type: "log", data: "latest visible line" });
    expect(host?.textContent).not.toContain("latest visible line");
    act(() => {
      document.dispatchEvent(new Event("visibilitychange"));
    });
    expect(host?.textContent).toContain("4 dropped");
    expect(host?.textContent).toContain("latest visible line");
    act(() => {
      jest.advanceTimersByTime(40);
    });
    expect(host?.textContent?.match(/latest visible line/g)).toHaveLength(1);
  } finally {
    jest.useRealTimers();
  }
});

test("a valid frame ID of zero still flushes when the tab becomes visible", () => {
  let frames = 0;
  globalThis.requestAnimationFrame = () => frames++;
  globalThis.cancelAnimationFrame = () => {};
  const ws = mountViewer();
  deliver(ws, { type: "subscribed" });
  deliver(ws, { type: "log", data: "stalled" });
  act(() => {
    document.dispatchEvent(new Event("visibilitychange"));
  });
  expect(shownLines()).toEqual(["stalled"]);
});

test("switching containers before a frame preserves queued lines and drop counts on their original tab", async () => {
  jest.useFakeTimers();
  try {
    const ws = mountViewer(["app", "sidecar"]);
    deliver(ws, { type: "subscribed" });
    deliver(ws, { type: "log", data: "pending app line" });
    deliver(ws, { type: "dropped", count: 5 });
    const select = async (name: string) => {
      const tab = Array.from(host?.querySelectorAll("button") ?? []).find(
        (b) => b.textContent === name,
      );
      act(() => tab?.click());
      await settle();
    };
    await select("sidecar");
    expect(host?.textContent).not.toContain("pending app line");
    expect(host?.textContent).not.toContain("5 dropped");
    await select("app");
    expect(shownLines()).toEqual(["pending app line"]);
    expect(host?.textContent).toContain("5 dropped");
  } finally {
    jest.useRealTimers();
  }
});
