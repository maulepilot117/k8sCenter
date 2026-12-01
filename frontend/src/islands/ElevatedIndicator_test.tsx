import { afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import { stepUpGrants } from "@/lib/step-up.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: ElevatedIndicator, formatRemaining } = await import(
  "./ElevatedIndicator.tsx"
);

let calls: Array<{ method: string; url: string }> = [];
/** What GET /auth/stepup answers with; DELETE closes the window. */
let remaining = 0;

beforeEach(() => {
  calls = [];
  remaining = 0;
  setAccessToken("t");
  globalThis.fetch = (async (
    input: string | URL | Request,
    init?: RequestInit,
  ) => {
    const method = init?.method ?? "GET";
    calls.push({ method, url: String(input) });
    if (method === "DELETE") {
      remaining = 0;
      return json({ active: false });
    }
    return json({
      active: remaining > 0,
      remainingSeconds: remaining,
      methods: ["password"],
      windowSeconds: 600,
    });
  }) as typeof globalThis.fetch;
});

afterEach(() => {
  globalThis.fetch = bunFetch;
});

function indicator() {
  return body().queryByRole("status");
}

test("formatRemaining shows minutes and zero-padded seconds", () => {
  expect(formatRemaining(600)).toBe("10:00");
  expect(formatRemaining(125)).toBe("2:05");
  expect(formatRemaining(0.4)).toBe("0:01");
  expect(formatRemaining(-3)).toBe("0:00");
});

test("shows nothing while no window is open", async () => {
  render(<ElevatedIndicator />);
  await settle();
  expect(calls).toEqual([{ method: "GET", url: "/api/v1/auth/stepup" }]);
  expect(indicator()).toBeNull();
});

test("shows the time left in an open window", async () => {
  remaining = 125;
  render(<ElevatedIndicator />);
  await settle();
  expect(indicator()?.textContent).toContain("Elevated 2:05");
});

test("reads the window again after a confirmation opens one", async () => {
  render(<ElevatedIndicator />);
  await settle();
  expect(indicator()).toBeNull();

  remaining = 600;
  await act(async () => {
    stepUpGrants.value++;
  });
  await settle();
  expect(indicator()?.textContent).toContain("Elevated 10:00");
});

test("End closes the window early and hides the indicator", async () => {
  remaining = 300;
  render(<ElevatedIndicator />);
  await settle();
  fireEvent.click(
    body().getByRole("button", { name: "End elevated access now" }),
  );
  await settle();
  expect(calls.at(-1)).toEqual({
    method: "DELETE",
    url: "/api/v1/auth/stepup",
  });
  expect(indicator()).toBeNull();
});

test("hides itself when the window runs out", async () => {
  remaining = 1;
  render(<ElevatedIndicator />);
  await settle();
  expect(indicator()).not.toBeNull();
  remaining = 0;
  await act(async () => {
    await new Promise((r) => setTimeout(r, 1300));
  });
  await settle();
  expect(indicator()).toBeNull();
});

test("a failed read shows nothing", async () => {
  globalThis.fetch = (async () =>
    new Response(JSON.stringify({ error: { code: 503, message: "down" } }), {
      status: 503,
    })) as unknown as typeof globalThis.fetch;
  render(<ElevatedIndicator />);
  await settle();
  expect(indicator()).toBeNull();
});
