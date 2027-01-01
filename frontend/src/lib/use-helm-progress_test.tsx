import { afterEach, expect, test } from "bun:test";
import { renderHook } from "@testing-library/react";
import { act, json, setupDom, waitFor } from "@/src/test-utils/render.tsx";

setupDom({ browser: true });
const { useHelmProgress } = await import("./use-helm-progress.ts");
const { switchCluster } = await import("./cluster.ts");
const { setAccessToken } = await import("@/lib/api.ts");
const { useAuth } = await import("@/lib/auth.ts");
const originalFetch = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = originalFetch;
  act(() => switchCluster("local", "local"));
});

function polling(
  maxWaitMs?: number,
  kind: "upgrade" | "install" | "rollback" = "upgrade",
) {
  const pending: {
    signal: AbortSignal;
    resolve: (response: Response) => void;
  }[] = [];
  // Deliberately resolve even after abort to check the late-answer guard.
  globalThis.fetch = ((url: RequestInfo | URL, init?: RequestInit) => {
    if (!String(url).startsWith("/api/v1/helm/releases/")) {
      return Promise.resolve(json(null, 503));
    }
    return new Promise<Response>((resolve) => {
      pending.push({ signal: init?.signal as AbortSignal, resolve });
    });
  }) as unknown as typeof fetch;
  const accepted: number[] = [];
  const view = renderHook(
    (path: string) =>
      useHelmProgress(path, 5, (r) => accepted.push(r.revision), maxWaitMs),
    { initialProps: "/v1/helm/releases/shop/app" },
  );
  const start = () =>
    act(() =>
      view.result.current.start(kind, kind === "install" ? 0 : 1, "2.0.0"),
    );
  start();
  return {
    pending,
    accepted,
    start,
    progress: () => view.result.current.progress,
    unmount: view.unmount,
    navigate: () => view.rerender("/v1/helm/releases/shop/other"),
  };
}

const deployed = () => json({ revision: 2, status: "deployed", history: [] });

test("a pending rollback waits for the settled revision", async () => {
  const p = polling(undefined, "rollback");
  await waitFor(() => expect(p.pending).toHaveLength(1));
  await act(async () =>
    p.pending[0].resolve(json({ revision: 2, status: "pending-rollback" })),
  );
  expect(p.progress()?.phase).toBe("running");
  await waitFor(() => expect(p.pending).toHaveLength(2));
  await act(async () => p.pending[1].resolve(deployed()));
  expect(p.accepted).toEqual([2]);
  expect(p.progress()?.phase).toBe("done");
});

const alice = {
  id: "alice",
  username: "alice",
  provider: "local",
  kubernetesUsername: "alice",
  kubernetesGroups: [],
  roles: [],
};
const token = (sid: string, nonce: number) =>
  `h.${btoa(JSON.stringify({ sub: "alice", provider: "local", sid, nonce }))}.s`;

test("renewal keeps the read, but a replacement session cannot resume it", async () => {
  const user = useAuth().user;
  const previous = user.peek();
  try {
    user.value = alice;
    setAccessToken(token("first", 1));
    const p = polling();
    await waitFor(() => expect(p.pending).toHaveLength(1));
    act(() => setAccessToken(token("first", 2)));
    expect(p.pending[0].signal.aborted).toBe(false);
    act(() => {
      setAccessToken(null);
      setAccessToken(token("second", 1));
      user.value = { ...alice };
    });
    expect(p.pending[0].signal.aborted).toBe(true);
    await act(async () => {
      p.pending[0].resolve(deployed());
      await Bun.sleep(40);
    });
    expect(p.accepted).toEqual([]);
    expect(p.pending).toHaveLength(1);
    expect(p.progress()).toBeNull();
  } finally {
    act(() => {
      setAccessToken(null);
      user.value = previous;
    });
  }
});

test("replacing the user clears the operation even before a token notification", async () => {
  const user = useAuth().user;
  const previous = user.peek();
  try {
    user.value = alice;
    const p = polling();
    await waitFor(() => expect(p.pending).toHaveLength(1));
    act(() => {
      user.value = { ...alice, id: "other", username: "other" };
    });
    expect(p.pending[0].signal.aborted).toBe(true);
    expect(p.progress()).toBeNull();
    await act(async () => {
      await Bun.sleep(40);
    });
    expect(p.pending).toHaveLength(1);
  } finally {
    act(() => {
      user.value = previous;
    });
  }
});

test("an install redirect can finish after initial user bootstrap", async () => {
  const user = useAuth().user;
  const previous = user.peek();
  try {
    user.value = null;
    const p = polling(undefined, "install");
    act(() => {
      setAccessToken(token("first", 1));
      user.value = alice;
    });
    await waitFor(() => expect(p.pending).toHaveLength(1));
    await act(async () => p.pending[0].resolve(deployed()));
    expect(p.accepted).toEqual([2]);
    expect(p.progress()?.phase).toBe("done");
  } finally {
    act(() => {
      setAccessToken(null);
      user.value = previous;
    });
  }
});

test("one outstanding release read, aborted on unmount", async () => {
  const p = polling();
  await waitFor(() => expect(p.pending.length).toBeGreaterThan(0));
  await act(async () => {
    await Bun.sleep(40);
  });
  expect(p.pending).toHaveLength(1);
  expect(p.pending[0].signal.aborted).toBe(false);
  p.unmount();
  expect(p.pending[0].signal.aborted).toBe(true);
});

test("the deadline cancels even a stalled read and ignores late success", async () => {
  const p = polling(100);
  await waitFor(() => expect(p.progress()?.phase).toBe("timeout"));
  expect(p.pending).toHaveLength(1);
  expect(p.pending[0].signal.aborted).toBe(true);
  await act(async () => p.pending[0].resolve(deployed()));
  expect(p.progress()?.phase).toBe("timeout");
  expect(p.accepted).toEqual([]);
});

test("an identical new operation supersedes the old read, then retries a missed tick", async () => {
  const p = polling();
  await waitFor(() => expect(p.pending).toHaveLength(1));
  p.start();
  expect(p.pending[0].signal.aborted).toBe(true);
  await waitFor(() => expect(p.pending).toHaveLength(2));
  await act(async () => {
    p.pending[0].resolve(deployed());
    p.pending[1].resolve(json(null, 503));
  });
  expect(p.accepted).toEqual([]);
  await waitFor(() => expect(p.pending).toHaveLength(3));
  await act(async () => p.pending[2].resolve(deployed()));
  expect(p.progress()?.phase).toBe("done");
  expect(p.accepted).toEqual([2]);
});

for (const change of ["route", "cluster"]) {
  test(`a ${change} change does not transfer a write to another release`, async () => {
    const p = polling();
    await waitFor(() => expect(p.pending).toHaveLength(1));
    if (change === "route") p.navigate();
    else act(() => switchCluster("other", "gen-b"));
    expect(p.pending[0].signal.aborted).toBe(true);
    await act(async () => {
      p.pending[0].resolve(deployed());
      await Bun.sleep(40);
    });
    expect(p.progress()).toBeNull();
    expect(p.accepted).toEqual([]);
    expect(p.pending).toHaveLength(1);
  });
}
