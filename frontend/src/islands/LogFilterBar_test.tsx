import { afterAll, afterEach, expect, test } from "bun:test";
import { act, fireEvent, render, setupDom } from "@/src/test-utils/render.tsx";

/**
 * The filter bar starts from the global namespace picker. The picker's
 * "all namespaces" value is the sentinel string "all", which is not a
 * namespace: copying it in queried `{namespace="all"}` and found nothing.
 * With no namespace and no other filter the selector must still match
 * something, because Loki rejects an empty `{}`.
 *
 * Fetch answers every label lookup with an empty list and is put back
 * afterwards.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

globalThis.fetch = (async () =>
  new Response(JSON.stringify({ data: [] }), {
    status: 200,
    headers: { "Content-Type": "application/json" },
  })) as unknown as typeof fetch;

const { default: LogFilterBar } = await import("./LogFilterBar.tsx");
const { selectedNamespace } = await import("@/src/lib/namespace.ts");

afterAll(() => {
  globalThis.fetch = bunFetch;
});

afterEach(() => {
  selectedNamespace.value = "all";
});

function mountAndRun(): { query: string; select: HTMLSelectElement } {
  const queries: string[] = [];
  const { container } = render(
    <LogFilterBar
      onSearch={(q) => queries.push(q)}
      onLiveTail={() => {}}
      onStopTail={() => {}}
      isTailing={false}
      loading={false}
    />,
  );
  const run = [...container.querySelectorAll("button")].find(
    (b) => b.textContent?.trim() === "Run",
  );
  if (!run) throw new Error("Run button not rendered");
  act(() => run.click());
  return {
    query: queries[0] ?? "",
    select: container.querySelector("select") as HTMLSelectElement,
  };
}

test("all namespaces queries every namespace, not one named 'all'", () => {
  selectedNamespace.value = "all";
  const { query, select } = mountAndRun();
  expect(query).not.toContain('"all"');
  expect(query).toBe('{namespace=~".+"}');
  expect(select.value).toBe("");
});

test("a selected namespace is carried into the query", () => {
  selectedNamespace.value = "team-a";
  const { query } = mountAndRun();
  expect(query).toBe('{namespace="team-a"}');
});

test("the Warning level also matches level=warning", () => {
  const queries: string[] = [];
  const { container } = render(
    <LogFilterBar
      onSearch={(q) => queries.push(q)}
      onLiveTail={() => {}}
      onStopTail={() => {}}
      isTailing={false}
      loading={false}
    />,
  );
  fireEvent.change(
    container.querySelector('select[aria-label="Level"]') as HTMLSelectElement,
    { target: { value: "warn" } },
  );
  const run = [...container.querySelectorAll("button")].find(
    (b) => b.textContent?.trim() === "Run",
  );
  act(() => run?.click());
  expect(queries.at(-1)).toContain('level=~"(?i)warn(ing)?"');
});

test("quotes in the search text are escaped, not pasted into the query", () => {
  const queries: string[] = [];
  const { container } = render(
    <LogFilterBar
      onSearch={(q) => queries.push(q)}
      onLiveTail={() => {}}
      onStopTail={() => {}}
      isTailing={false}
      loading={false}
    />,
  );
  fireEvent.change(
    container.querySelector('input[placeholder^="Search"]') as HTMLInputElement,
    { target: { value: 'status="failed"' } },
  );
  const run = [...container.querySelectorAll("button")].find(
    (b) => b.textContent?.trim() === "Run",
  );
  act(() => run?.click());
  expect(queries.at(-1)).toContain('|= "status=\\"failed\\""');
});

test("a LogQL query still names the selected namespace", () => {
  selectedNamespace.value = "team-a";
  const scopes: string[] = [];
  const { container } = render(
    <LogFilterBar
      onSearch={(...args) => scopes.push(args[5])}
      onLiveTail={() => {}}
      onStopTail={() => {}}
      isTailing={false}
      loading={false}
    />,
  );
  const press = (label: string) =>
    act(() =>
      [...container.querySelectorAll("button")]
        .find((b) => b.textContent?.trim() === label)
        ?.click(),
    );
  press("LogQL");
  press("Run");
  // Without it the server refuses the query of anyone who is not an admin.
  expect(scopes).toEqual(["team-a"]);
});
