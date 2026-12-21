import { afterAll, expect, test } from "bun:test";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });
const { default: HelmRollbackReview } = await import(
  "./HelmRollbackReview.tsx"
);
afterAll(() => {
  globalThis.fetch = bunFetch;
});

const PREVIEW = {
  fromRevision: 3,
  toRevision: 1,
  fromVersion: "1.2.0",
  toVersion: "1.0.0",
  valuesDiff: "-a: 1\n+a: 2",
  valuesDiffTruncated: false,
  manifestDiff: "",
  manifestDiffTruncated: false,
};

test("confirm posts the target revision with the previewed revision as expectRevision", async () => {
  const posts: { path: string; body: Record<string, unknown> }[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    posts.push({ path: String(input), body: JSON.parse(String(init?.body)) });
    return String(input).endsWith("/preview")
      ? json(PREVIEW)
      : json({ revision: 3 }, 202);
  }) as unknown as typeof fetch;
  let started = 0;
  render(
    <HelmRollbackReview
      namespace="team-a"
      name="web"
      revision={3}
      target={1}
      onClose={() => {}}
      onStarted={() => started++}
    />,
  );
  const btn = (await waitFor(() => {
    const b = body().getByRole("button", {
      name: "Roll back to revision 1",
    }) as HTMLButtonElement;
    expect(b.disabled).toBe(false); // the preview has landed
    return b;
  })) as HTMLButtonElement;
  expect(posts[0].path).toContain("/rollback/preview");
  expect(posts[0].body).toEqual({ revision: 1 });
  await act(async () => {
    fireEvent.click(btn);
  });
  await waitFor(() => expect(started).toBe(1));
  expect(posts[1].path).toMatch(/\/rollback$/);
  expect(posts[1].body).toEqual({ revision: 1, expectRevision: 3 });
});

test("a 409 shows the server message", async () => {
  globalThis.fetch = (async (input: RequestInfo | URL) =>
    String(input).endsWith("/preview")
      ? json(PREVIEW)
      : new Response(
          JSON.stringify({
            error: {
              code: 409,
              message: "moved on",
              reason: "release_changed",
            },
          }),
          { status: 409, headers: { "Content-Type": "application/json" } },
        )) as unknown as typeof fetch;
  let conflicts = 0;
  render(
    <HelmRollbackReview
      namespace="team-a"
      name="web"
      revision={3}
      target={1}
      onClose={() => {}}
      onStarted={() => {}}
      onConflict={() => conflicts++}
    />,
  );
  const btn = await waitFor(() => {
    const b = body().getByRole("button", {
      name: "Roll back to revision 1",
    }) as HTMLButtonElement;
    expect(b.disabled).toBe(false); // the preview has landed
    return b;
  });
  await act(async () => {
    fireEvent.click(btn);
  });
  await waitFor(() => body().getByText("moved on"));
  expect(conflicts).toBe(1);
});
