import { afterAll, afterEach, beforeEach, expect, test } from "bun:test";
import { setAccessToken } from "@/lib/api.ts";
import {
  act,
  body,
  fireEvent,
  json,
  render,
  settle,
  setupDom,
} from "@/src/test-utils/render.tsx";

/**
 * The StatefulSet wizard offers maxUnavailable for rolling updates only where
 * the selected cluster keeps the field (GET /v1/wizards/features); elsewhere
 * the input is disabled with a note naming the feature gate and nothing is
 * sent.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: StatefulSetWizard } = await import("./StatefulSetWizard.tsx");

let supported: boolean | null = true;
let previewed: Record<string, unknown> | null = null;

beforeEach(() => {
  supported = true;
  previewed = null;
  setAccessToken("t");
  globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
    const url = String(input);
    if (url.includes("/v1/wizards/features")) {
      return json({
        hpaScaleToZero: null,
        hpaTolerance: null,
        statefulSetMaxUnavailable: supported,
      });
    }
    if (url.endsWith("/v1/wizards/statefulset/preview")) {
      previewed = JSON.parse(String(init?.body));
      return json({ yaml: "kind: StatefulSet\n" });
    }
    return json([]);
  }) as typeof fetch;
});

afterEach(() => {
  setAccessToken(null);
});

afterAll(() => {
  globalThis.fetch = bunFetch;
});

function type(el: Element, value: string) {
  fireEvent.input(el, { target: { value } });
}

async function next() {
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: /^Continue/ }));
  });
  await act(settle);
}

function maxUnavailable(): HTMLInputElement {
  return body().getByPlaceholderText("1 or 25%") as HTMLInputElement;
}

async function open() {
  render(<StatefulSetWizard onClose={() => {}} />);
  await act(settle);
  type(body().getByPlaceholderText("my-statefulset"), "db");
}

async function toPreview() {
  await next();
  type(body().getByPlaceholderText("nginx:latest"), "postgres:16");
  await next();
}

test("sends maxUnavailable when the cluster keeps the field", async () => {
  await open();
  expect(maxUnavailable().disabled).toBe(false);
  type(maxUnavailable(), "25%");
  await toPreview();
  expect(previewed?.maxUnavailable).toBe("25%");
});

test("rejects 0 and out-of-range percentages before moving on", async () => {
  await open();
  for (const bad of ["0", "101%", "abc"]) {
    type(maxUnavailable(), bad);
    await next();
    body().getByText(/pod count of at least 1/);
  }
  expect(previewed).toBeNull();
});

test("on a cluster without the feature gate the field is disabled with a note and not sent", async () => {
  supported = false;
  await open();
  expect(maxUnavailable().disabled).toBe(true);
  body().getByText(/MaxUnavailableStatefulSet feature gate/);
  await toPreview();
  expect(previewed).not.toBeNull();
  expect(previewed && "maxUnavailable" in previewed).toBe(false);
});

test("when the check could not tell, the field stays usable", async () => {
  supported = null;
  await open();
  expect(maxUnavailable().disabled).toBe(false);
});

test("a namespace created in the wizard stays selected", async () => {
  await open();
  const select = () => body().getByLabelText("Namespace") as HTMLSelectElement;
  fireEvent.change(select(), { target: { value: "__create__" } });
  type(body().getByLabelText("New namespace name"), "team-b");
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Create" }));
  });
  await act(settle);
  expect(select().value).toBe("team-b");
});
