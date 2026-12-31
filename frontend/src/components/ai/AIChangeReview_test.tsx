import { afterEach, beforeEach, expect, jest, mock, test } from "bun:test";
import type { AIPlan } from "@/lib/ai-api.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const fetchBefore = globalThis.fetch;
setupDom({ browser: true });
const { WorkloadReview } = await import("./WorkloadReview.tsx");
const { AIChangeReview } = await import("./AIChangeReview.tsx");
const { setAccessToken } = await import("@/lib/api.ts");
const { useAuth } = await import("@/lib/auth.ts");
const { currentTarget, switchCluster } = await import("@/lib/cluster.ts");
const before = currentTarget();
const deployment = "925c8912-f479-430d-823d-b93a6f529e55";
const service = "f7170e61-1cf7-4d48-bb18-abf270617afd";
const plan: AIPlan = {
  id: "c558fafe-be93-4109-89ef-e8d312cf7650",
  operationId: "fd438e2e-9b28-48cf-9907-b222ea212fb7",
  digest: "d".repeat(64),
  revision: 1,
  clusterId: "local",
  generation: "local",
  agentId: "deployment",
  agentRev: 1,
  policyRev: 4,
  advisory: false,
  approvalEligible: true,
  createdAt: "2026-01-01T00:00:00Z",
  expiresAt: "2099-01-01T00:00:00Z",
  items: [
    {
      operationId: deployment,
      verb: "create",
      target: "apps/v1/deployments/shop/cart",
      expectedAbsence: true,
      ownership: "new",
      request: { kind: "Deployment", spec: { replicas: 2 } },
      dryRun: {
        kind: "Deployment",
        spec: { replicas: 2, revisionHistoryLimit: 3 },
      },
      diff: { spec: { replicas: 2 } },
      risks: ["Admission might change."],
    },
  ],
  observations: ["Dependency coverage is incomplete."],
  predictions: ["Pods may restart."],
};
const calls: {
  path: string;
  payload?: { operationId: string; digest: string };
  signal?: AbortSignal | null;
}[] = [];
let current: unknown;
let operationId: string;
let lostResponse: boolean;
let rejectUnavailable: boolean;
let rejectConflict: boolean;
let approveStatus: number;
let operationMissing: boolean;
const published: string[] = [];
const originalChannel = Object.getOwnPropertyDescriptor(
  window,
  "BroadcastChannel",
);
let invalidate: () => void;
let health: string;
let serviceDrift: boolean;
const approve = () =>
  fireEvent.click(body().getByRole("button", { name: "Approve change" }));
beforeEach(() => {
  switchCluster("local", "local");
  useAuth().user.value = {
    id: "a",
    username: "admin",
    provider: "local",
    roles: ["admin"],
    kubernetesUsername: "admin",
    kubernetesGroups: [],
    aiEnabled: true,
  };
  setAccessToken(
    `eyJhbGciOiJIUzI1NiJ9.${btoa(JSON.stringify({ sub: "a", provider: "local", sid: "session" })).replaceAll("=", "")}.c2ln`,
  );
  current = plan;
  operationId = "";
  lostResponse = false;
  rejectUnavailable = false;
  rejectConflict = false;
  approveStatus = 200;
  operationMissing = false;
  published.length = 0;
  Object.defineProperty(window, "BroadcastChannel", {
    configurable: true,
    value: class {
      onmessage?: (message: { data: string }) => void;
      constructor(name: string) {
        if (name === "kc-ai-plan")
          invalidate = () => this.onmessage?.({ data: plan.id });
      }
      postMessage(id: string) {
        published.push(id);
      }
      close() {}
    },
  });
  health = "failed";
  serviceDrift = false;
  calls.length = 0;
  globalThis.fetch = (async (input: string, init: RequestInit) => {
    const path = String(input).split("/api/v1/")[1];
    const payload = init.body ? JSON.parse(String(init.body)) : undefined;
    calls.push({ path, payload, signal: init.signal });
    if (path === `ai/plans/${plan.id}`) return json(await current);
    if (path.endsWith("/reject"))
      return json(
        { id: plan.id, status: "rejected" },
        rejectUnavailable ? 503 : rejectConflict ? 409 : 200,
      );
    if (path.endsWith("/approve")) {
      operationId = payload.operationId;
      if (lostResponse) throw new Error("simulated disconnect");
      return json({ operationId }, approveStatus);
    }
    if (path === `ai/operations/${operationId}` && !operationMissing)
      return json({
        operationId,
        planId: plan.id,
        clusterId: plan.clusterId,
        generation: plan.generation,
        items: [
          {
            operationId: deployment,
            status: "succeeded",
            receiptId: deployment,
          },
          {
            operationId: service,
            status: serviceDrift ? "succeeded" : "skipped",
          },
        ],
      });
    if (path === `ai/operations/${operationId}/verify`)
      return json({
        operationId,
        items: [
          {
            operationId: service,
            status: serviceDrift ? "drifted" : "skipped",
          },
          {
            operationId: deployment,
            status: health,
            observedGeneration: 3,
            generation: 4,
            availableReplicas: 0,
            desiredReplicas: 2,
          },
        ],
      });
    if (path === `changes/${deployment}`)
      return json({
        operationId: deployment,
        clusterId: "local",
        clusterGeneration: "local",
        state: "applied",
        documentCount: 1,
        recordedThrough: 1,
        summary: { total: 1, notRecorded: 0 },
        verification: { state: "pending" },
        objects: [{ index: 0 }],
      });
    return json({}, 404);
  }) as unknown as typeof fetch;
});
afterEach(() => {
  if (originalChannel)
    Object.defineProperty(window, "BroadcastChannel", originalChannel);
  else Reflect.deleteProperty(window, "BroadcastChannel");
  jest.useRealTimers();
  globalThis.fetch = fetchBefore;
  useAuth().user.value = null;
  switchCluster(before.clusterId, before.generation);
});

test("review shows both payloads and keeps impact separate from incomplete observations", async () => {
  const { container } = render(
    <AIChangeReview planID={plan.id} onComplete={mock()} />,
  );
  await settle();
  for (const text of [
    "Submitted request",
    "Admitted dry run",
    "revisionHistoryLimit",
    "Dependency coverage is incomplete.",
    "Pods may restart.",
    "Admission might change.",
  ])
    expect(container.textContent).toContain(text);
  expect(
    container.querySelector('a[href="/workloads/deployments/shop/cart"]'),
  ).toBeTruthy();
  expect(calls.map((c) => c.path)).toEqual([`ai/plans/${plan.id}`]);
});

test("a server-side change since review prevents stale submission without cross-tab notifications", async () => {
  const edit = mock();
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={plan}
      onComplete={mock()}
      onEdit={edit}
    />,
  );
  current = { ...plan, digest: "e".repeat(64) };
  approve();
  await settle();
  expect(calls.map((c) => c.path)).toEqual([`ai/plans/${plan.id}`]);
  expect(body().getByText(/preview is stale/)).toBeTruthy();
  fireEvent.click(body().getByRole("button", { name: "Re-preview" }));
  await settle();
  expect(calls.at(-1)?.path).toBe(`ai/plans/${plan.id}/reject`);
  expect(edit).toHaveBeenCalledTimes(1);
});

test.each(["rate limit", "missing operation", "wrong items", "channel"])(
  "requires server retirement after %s",
  async (reason) => {
    const edit = mock();
    const preview = plan;
    render(
      <AIChangeReview
        planID={plan.id}
        initialPlan={preview}
        onComplete={mock()}
        onEdit={edit}
      />,
    );
    if (reason === "channel") act(() => invalidate());
    else {
      approveStatus = reason === "rate limit" ? 429 : 503;
      operationMissing = reason === "missing operation";
      approve();
      await settle();
    }
    expect(published).toEqual([]);
    if (reason === "rate limit")
      expect(calls.some((c) => c.path.includes("operations/"))).toBe(false);
    expect(
      body()
        .queryByRole("button", { name: "Approve change" })
        ?.hasAttribute("disabled") ?? true,
    ).toBe(true);
    const editButton = () =>
      body().getByRole("button", { name: /Edit draft|Re-preview/ });
    rejectConflict = true;
    fireEvent.click(editButton());
    await settle();
    expect(edit).not.toHaveBeenCalled();
    expect(published).toEqual([]);
    expect(calls.at(-1)?.path).toBe(`ai/plans/${plan.id}/reject`);
    rejectConflict = false;
    fireEvent.click(editButton());
    await settle();
    expect(edit).toHaveBeenCalledWith(preview);
    expect(published).toEqual([plan.id]);
  },
);

test("local expiry only offers a fresh blank draft and never retires or reuses the plan", async () => {
  const edit = mock();
  const start = mock();
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={{ ...plan, expiresAt: "2000-01-01T00:00:00Z" }}
      onComplete={mock()}
      onEdit={edit}
      onStartOver={start}
    />,
  );
  fireEvent.click(body().getByRole("button", { name: "Start new draft" }));
  await settle();
  expect(start).toHaveBeenCalledWith();
  expect(edit).not.toHaveBeenCalled();
  expect(published).toEqual([]);
  expect(calls).toHaveLength(0);
});

test("same-turn approval clicks share a single revalidation and receipt", async () => {
  const read = Promise.withResolvers<AIPlan>();
  current = read.promise;
  lostResponse = true;
  const submitting = mock();
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={plan}
      onSubmitting={submitting}
      onComplete={mock()}
    />,
  );
  const button = body().getByRole("button", { name: "Approve change" });
  act(() => {
    button.click();
    button.click();
  });
  await settle();
  const pending = calls.map((call) => call.path);
  read.resolve(plan);
  await settle();
  expect(pending).toEqual([`ai/plans/${plan.id}`]);
  expect(calls.filter((call) => call.payload)).toHaveLength(1);
  expect(submitting).toHaveBeenCalledTimes(1);
  expect(submitting).toHaveBeenCalledWith(operationId);
  expect(
    calls.some((call) => call.path === `ai/operations/${operationId}`),
  ).toBe(true);
});

test("another tab can still invalidate an approval during revalidation", async () => {
  const read = Promise.withResolvers<AIPlan>();
  current = read.promise;
  render(
    <AIChangeReview planID={plan.id} initialPlan={plan} onComplete={mock()} />,
  );
  approve();
  await settle();
  act(() => invalidate());
  read.resolve(plan);
  await settle();
  expect(calls.map((call) => call.path)).toEqual([`ai/plans/${plan.id}`]);
  expect(body().getByText(/preview is stale/i)).toBeTruthy();
});

test("scope change during revalidation discards the response and the old preview", async () => {
  const read = Promise.withResolvers<AIPlan>();
  current = read.promise;
  const { container } = render(
    <AIChangeReview planID={plan.id} initialPlan={plan} onComplete={mock()} />,
  );
  approve();
  await settle();
  act(() => switchCluster("another", "v2"));
  read.resolve(plan);
  await settle();
  expect(calls[0].signal?.aborted).toBe(true);
  expect(calls).toHaveLength(1);
  expect(container.textContent).not.toContain("revisionHistoryLimit");
});

test.each([
  { advisory: true },
  { approvalEligible: false },
  { expiresAt: "2000-01-01T01:00:00Z" },
])("ineligible preview blocks approval %o", (flags) => {
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={{ ...plan, ...flags }}
      onComplete={mock()}
    />,
  );
  expect(
    body()
      .queryByRole("button", { name: "Approve change" })
      ?.hasAttribute("disabled") ?? true,
  ).toBe(true);
  expect(calls).toHaveLength(0);
});

test("edit must retire the old plan before returning the draft, even on retry", async () => {
  const edit = mock();
  const dismiss = mock();
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={plan}
      onComplete={mock()}
      onEdit={edit}
      onDismiss={dismiss}
    />,
  );
  const editButton = () => body().getByRole("button", { name: "Edit draft" });
  rejectUnavailable = true;
  fireEvent.click(editButton());
  await settle();
  expect(edit).not.toHaveBeenCalled();
  expect(
    body()
      .getByRole("button", { name: "Approve change" })
      .hasAttribute("disabled"),
  ).toBe(true);
  rejectUnavailable = false;
  fireEvent.click(editButton());
  await settle();
  expect(edit).toHaveBeenCalledWith(plan);
  expect(dismiss).not.toHaveBeenCalled();
  expect(calls.filter((c) => c.payload).map((c) => c.path)).toEqual([
    `ai/plans/${plan.id}/reject`,
    `ai/plans/${plan.id}/reject`,
  ]);
});

test("reject invalidates the plan without starting an operation", async () => {
  const dismiss = mock();
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={plan}
      onComplete={mock()}
      onDismiss={dismiss}
    />,
  );
  fireEvent.click(body().getByRole("button", { name: "Reject" }));
  await settle();
  expect(calls.filter((c) => c.payload).map((c) => c.path)).toEqual([
    `ai/plans/${plan.id}/reject`,
  ]);
  expect(dismiss).toHaveBeenCalledTimes(1);
  expect(operationId).toBe("");
});

const bundle: AIPlan = {
  ...plan,
  items: [
    ...plan.items,
    {
      ...plan.items[0],
      operationId: service,
      target: "core/v1/services/shop/cart",
      request: { kind: "Service" },
      dryRun: { kind: "Service" },
    },
  ],
};
test.each([false, true])(
  "one approval, per-object results and no rollback, lost response %s",
  async (lost) => {
    lostResponse = lost;
    current = bundle;
    const complete = mock();
    const { container } = render(
      <AIChangeReview
        planID={plan.id}
        initialPlan={bundle}
        onComplete={complete}
      />,
    );
    approve();
    await settle();
    expect(calls.filter((c) => c.payload).map((c) => c.payload)).toEqual([
      { operationId, digest: plan.digest },
    ]);
    expect(operationId).not.toBe(plan.operationId);
    if (!lost) expect(complete).toHaveBeenCalledWith(operationId);
    expect(published).toEqual([plan.id]);
    for (const copy of [
      "Partial",
      "Rollout failed",
      "0 / 2",
      "3 / 4",
      "skipped",
      "No automatic rollback",
    ])
      expect(container.textContent).toContain(copy);
    expect(
      body().getByRole("link", { name: /View change receipt/ }),
    ).toBeTruthy();
    expect(body().queryByRole("button", { name: "Approve change" })).toBeNull();
  },
);

test("rerendering the same preview keeps an in-flight approval bound to its scope", async () => {
  const read = Promise.withResolvers<AIPlan>();
  current = read.promise;
  const complete = mock();
  const review = () => (
    <AIChangeReview
      planID={plan.id}
      initialPlan={bundle}
      onComplete={complete}
    />
  );
  const { rerender } = render(review());
  approve();
  await settle();
  rerender(review());
  read.resolve(bundle);
  await settle();
  expect(complete).toHaveBeenCalledTimes(1);
  expect(calls.filter((c) => c.payload)).toHaveLength(1);
});

test("deadline marks only progressing rollout unknown, preserves Service drift and never replays approval", async () => {
  current = bundle;
  health = "progressing";
  serviceDrift = true;
  jest.useFakeTimers();
  const { container } = render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={bundle}
      onComplete={mock()}
    />,
  );
  await act(async () => {
    approve();
  });
  expect(container.textContent).toContain("Rollout progressing");
  await act(async () => {
    jest.advanceTimersByTime(4000);
  });
  expect(calls.filter((c) => c.path.endsWith("/verify"))).toHaveLength(2);
  await act(async () => {
    jest.advanceTimersByTime(120_000);
  });
  expect(container.textContent).toContain("Rollout unknown");
  expect(container.textContent).toContain("Last observed");
  expect(container.textContent).toContain("Service configuration drifted");
  const count = calls.length;
  await act(async () => {
    jest.advanceTimersByTime(120_000);
  });
  expect(calls).toHaveLength(count);
  expect(calls.filter((c) => c.payload)).toHaveLength(1);
});

test.each([true, false])(
  "read-only operation recovery with matching plan %s",
  async (matching) => {
    operationId = plan.operationId;
    const { container } = render(
      <AIChangeReview
        planID={matching ? plan.id : service}
        recoverOperation={operationId}
        onComplete={mock()}
      />,
    );
    await settle();
    expect(calls.map((c) => c.path).sort()).toEqual(
      (matching
        ? [
            `ai/operations/${operationId}`,
            `ai/operations/${operationId}/verify`,
            `changes/${deployment}`,
          ]
        : [`ai/operations/${operationId}`]
      ).sort(),
    );
    expect(calls.filter((c) => c.payload)).toHaveLength(0);
    expect(container.textContent).not.toContain("Approve change");
    expect(container.textContent?.includes("Rollout failed")).toBe(matching);
  },
);

test("drifted rollout is terminal and never implicitly reverted", async () => {
  current = bundle;
  health = "drifted";
  jest.useFakeTimers();
  const { container } = render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={bundle}
      onComplete={mock()}
    />,
  );
  await act(async () => {
    approve();
  });
  await act(async () => {
    jest.advanceTimersByTime(120_000);
  });
  expect(container.textContent).toContain("Rollout drifted");
  expect(calls.filter((c) => c.path.endsWith("/verify"))).toHaveLength(1);
  expect(calls.filter((c) => c.payload)).toHaveLength(1);
});

test("scale review shows exact counts, impact and expiry and can only cancel or edit", async () => {
  const dismiss = jest.fn();
  const scaled: AIPlan = {
    ...plan,
    approvalEligible: false,
    items: [
      {
        ...plan.items[0],
        verb: "scale",
        scale: { current: 1, desired: 0 },
        expectedAbsence: false,
        request: { replicas: 0 },
        dryRun: { replicas: 0 },
        risks: ["No replicas will serve requests."],
      },
    ],
  };
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={scaled}
      onDismiss={dismiss}
      onComplete={() => {
        throw Error("unexpected approval");
      }}
    />,
  );
  await settle();
  for (const text of [
    "local",
    "shop",
    "cart",
    "1 → 0",
    "No replicas will serve requests.",
    "Expires",
  ])
    expect(document.body.textContent).toContain(text);
  expect(body().queryByRole("button", { name: "Approve change" })).toBeNull();
  fireEvent.click(body().getByRole("button", { name: "Cancel" }));
  await settle();
  expect(calls.map((c) => c.path)).toEqual(["ai/plans/" + plan.id + "/reject"]);
  expect(dismiss).toHaveBeenCalledTimes(1);
});

for (const scenario of ["Deployment", "Service", "unavailable"]) {
  test(`a governed draft requires the conversation target (${scenario})`, async () => {
    const matches = scenario !== "unavailable";
    const isService = scenario === "Service";
    const choice = {
      grantId: "allowed",
      model: "model",
      level: 2,
      workload: {
        namespace: "shop",
        deployment: "cart",
        service: "storefront",
        images: ["demo"],
        ports: [80],
        maxReplicas: 2,
        maxCpuMillis: 100,
        maxMemoryBytes: 1048576,
        serviceAccount: "default",
      },
    };
    const unrelated = {
      ...choice,
      grantId: "other",
      workload: { ...choice.workload, deployment: "wrong" },
    };
    const name = isService
      ? "core/v1/services/shop/storefront"
      : plan.items[0].target;
    const target = `${name}/uid`;
    let stale = true;
    const previews: unknown[] = [];
    globalThis.fetch = (async (input: string, init: RequestInit) => {
      if (String(input).endsWith("/ai/plans")) {
        previews.push(JSON.parse(String(init.body)));
        const item: AIPlan["items"][number] = {
          ...plan.items[0],
          target: name,
          operationId: isService ? service : deployment,
          verb: "update",
          expectedAbsence: false,
          uid: stale ? "replacement" : "uid",
        };
        const items = isService ? [...plan.items] : [];
        if (!isService || !stale) items.push(item);
        return json({ ...plan, items });
      }
      return json({
        generation: "local",
        incomplete: false,
        choices: matches ? [unrelated, choice] : [unrelated],
      });
    }) as unknown as typeof fetch;
    const { container } = render(
      <WorkloadReview
        conversation={{
          grantId: "allowed",
          target,
        }}
      />,
    );
    fireEvent.click(
      body().getByRole("button", { name: "Review workload draft" }),
    );
    await settle();
    expect(container.textContent).not.toContain("wrong");
    if (!matches) {
      expect(container.textContent).toContain("No matching workload");
      expect(container.querySelector("select")).toBeNull();
      return;
    }
    expect(container.textContent).toContain("shop / cart");
    fireEvent.click(
      body().getByRole("button", { name: "Generate Deployment" }),
    );
    const preview = () =>
      fireEvent.click(body().getByRole("button", { name: "Preview change" }));
    preview();
    await settle();
    expect(previews).toEqual([
      expect.objectContaining({
        grantId: "allowed",
        expectedTarget: target,
        yaml: expect.stringContaining(`kind: ${scenario}`),
      }),
    ]);
    expect(body().getByRole("alert").textContent).toContain("target");
    expect(body().queryByRole("button", { name: "Approve change" })).toBeNull();
    stale = false;
    preview();
    await settle();
    expect(body().getByRole("button", { name: "Approve change" })).toBeTruthy();
  });
}

const scalePlan: AIPlan = {
  ...plan,
  items: [
    {
      ...plan.items[0],
      verb: "scale",
      expectedAbsence: false,
      uid: "uid",
      resourceVersion: "27",
      ownership: "unmanaged",
      scale: { current: 1, desired: 2 },
      request: { replicas: 2 },
      dryRun: { replicas: 2 },
    },
  ],
};
test.each([true, false])(
  "eligible scale keeps only receipt reads after submission (lost %s)",
  async (lost) => {
    current = scalePlan;
    lostResponse = lost;
    operationMissing = true;
    const locate = mock();
    render(
      <AIChangeReview
        planID={plan.id}
        initialPlan={scalePlan}
        onComplete={mock()}
        onSubmitting={locate}
        onEdit={mock()}
        onDismiss={mock()}
      />,
    );
    approve();
    approve();
    await settle();
    expect(locate).toHaveBeenCalledWith(operationId);
    expect(calls.filter((c) => c.payload).map((c) => c.payload)).toEqual([
      { operationId, digest: plan.digest },
    ]);
    expect(calls.at(-1)?.path).toBe(`ai/operations/${operationId}`);
    expect(
      body().queryByRole("button", { name: /approve|cancel|edit|re-preview/i }),
    ).toBeNull();
    expect(body().getByRole("button", { name: "Close" })).toBeTruthy();
  },
);
test("scale admission must match the displayed count even on a fresh read", async () => {
  current = {
    ...scalePlan,
    items: [{ ...scalePlan.items[0], dryRun: { replicas: 4 } }],
  };
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={scalePlan}
      onComplete={mock()}
    />,
  );
  approve();
  await settle();
  expect(calls.map((c) => c.path)).toEqual([`ai/plans/${plan.id}`]);
  expect(body().getByText(/preview is stale/)).toBeTruthy();
});

test("a scale denial after submission still checks the original operation", async () => {
  current = scalePlan;
  approveStatus = 403;
  operationMissing = true;
  const locate = mock();
  render(
    <AIChangeReview
      planID={plan.id}
      initialPlan={scalePlan}
      onComplete={mock()}
      onSubmitting={locate}
    />,
  );
  approve();
  await settle();
  expect(locate).toHaveBeenCalledTimes(1);
  expect(calls.at(-1)?.path).toBe(`ai/operations/${operationId}`);
  expect(body().queryByRole("button", { name: /approve|cancel/i })).toBeNull();
  fireEvent.click(
    body().getByRole("button", { name: "Check operation again" }),
  );
  await settle();
  expect(calls.filter((c) => c.payload)).toHaveLength(1);
  expect(
    calls.filter((c) => c.path === `ai/operations/${operationId}`),
  ).toHaveLength(2);
});

test("closed assistant prefetch performs no private reads and scale recovery works before opening", async () => {
  const { default: Assistant } = await import("@/src/islands/AIAssistant.tsx");
  const { prefetchConversation } = await import(
    "@/src/lib/load-conversation.ts"
  );
  const previous = location.hash;
  try {
    render(<Assistant />);
    prefetchConversation();
    await settle();
    expect(calls).toHaveLength(0);
    operationId = deployment;
    act(() => {
      location.hash = "#scale-operation-" + operationId + "." + plan.id;
      window.dispatchEvent(new Event("hashchange"));
    });
    await settle();
    expect(
      calls.some(
        (c) => c.path.includes(operationId) || c.path.includes(plan.id),
      ),
    ).toBe(true);
  } finally {
    location.hash = previous;
  }
});
test("a context event opens the deferred assistant and rejects a mismatched cluster", async () => {
  const { default: Assistant } = await import("@/src/islands/AIAssistant.tsx");
  const { makeTarget, investigationEvent } = await import(
    "@/src/lib/ai-context.ts"
  );
  const target = makeTarget(
    currentTarget(),
    "deployments",
    "shop",
    "cart",
    "abc",
  );
  render(<Assistant />);
  const dispatch = (clusterId: string) =>
    act(() => {
      window.dispatchEvent(
        new CustomEvent(investigationEvent, {
          detail: { target: { ...target, clusterId }, intent: "investigate" },
        }),
      );
    });
  dispatch("other");
  expect(document.querySelector('[aria-label="AI assistant"]')).toBeNull();
  dispatch("local");
  expect(document.querySelector('[aria-label="AI assistant"]')).toBeTruthy();
  await settle();
  expect(calls.length).toBeGreaterThan(0);
});
