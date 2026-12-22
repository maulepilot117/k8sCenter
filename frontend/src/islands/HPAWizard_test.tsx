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
 * The HPA wizard offers scale to zero and a scaling tolerance only where the
 * selected cluster accepts them (GET /v1/wizards/features). An unsupported
 * option is disabled with a note naming the feature gate; scale to zero also
 * needs an External metric, because with no pods there is nothing to measure.
 */
const bunFetch = globalThis.fetch;
setupDom({ browser: true });

const { default: HPAWizard } = await import("./HPAWizard.tsx");

let supported = true;
let previewed: Record<string, unknown> | null = null;

beforeEach(() => {
  supported = true;
  previewed = null;
  setAccessToken("t");
  globalThis.fetch = (async (input: unknown, init?: RequestInit) => {
    const url = String(input);
    if (url.includes("/v1/wizards/features")) {
      return json({
        hpaScaleToZero: supported,
        hpaTolerance: supported,
        statefulSetMaxUnavailable: supported,
      });
    }
    if (url.endsWith("/v1/wizards/hpa/preview") && init?.method === "POST") {
      previewed = JSON.parse(String(init.body));
      return json({ yaml: "kind: HorizontalPodAutoscaler\n" });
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

function numberInputs(): HTMLInputElement[] {
  return [
    ...document.querySelectorAll<HTMLInputElement>('input[type="number"]'),
  ];
}

async function fillBasics() {
  render(<HPAWizard onClose={() => {}} />);
  await act(settle);
  type(body().getByPlaceholderText("e.g. my-app-hpa"), "worker-hpa");
  type(body().getByPlaceholderText("e.g. my-app"), "worker");
}

async function next() {
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: /^Continue/ }));
  });
  await act(settle);
}

test("on a cluster that supports them, sends minReplicas 0 with an External metric and the tolerances", async () => {
  await fillBasics();
  type(numberInputs()[0], "0");
  fireEvent.change(body().getByDisplayValue("Resource (CPU or memory)"), {
    target: { value: "External" },
  });
  type(body().getByPlaceholderText("e.g. queue_messages_ready"), "queue_depth");
  const [up] = body().getAllByPlaceholderText("10") as HTMLInputElement[];
  expect(up.disabled).toBe(false);
  type(up, "5");
  await next();

  expect(previewed).not.toBeNull();
  expect(previewed?.minReplicas).toBe(0);
  expect(previewed?.metrics).toEqual([
    {
      type: "External",
      metricName: "queue_depth",
      targetType: "AverageValue",
      targetAverageValue: 80,
    },
  ]);
  expect(previewed?.scaleUpTolerance).toBe(5);
  expect(previewed && "scaleDownTolerance" in previewed).toBe(false);
});

test("scale to zero without an External metric is refused before preview", async () => {
  await fillBasics();
  type(numberInputs()[0], "0");
  await next();
  body().getByText(/Scaling to zero needs at least one External metric/);
  expect(previewed).toBeNull();
});

test("on a cluster without the feature gates, the options are disabled with a note", async () => {
  supported = false;
  await fillBasics();
  for (const input of body().getAllByPlaceholderText("10")) {
    expect((input as HTMLInputElement).disabled).toBe(true);
  }
  body().getByText(/does not accept a custom tolerance/);
  body().getByText(/does not allow scaling to zero/);

  type(numberInputs()[0], "0");
  await next();
  expect(previewed).toBeNull();
});

test("the live manifest carries the metrics and tolerance", async () => {
  await fillBasics();
  type(body().getAllByPlaceholderText("10")[0] as HTMLElement, "5");
  const manifest = body().getByText("Manifest outline").closest("div")
    ?.parentElement?.textContent;
  expect(manifest).toContain("averageUtilization");
  expect(manifest).toContain("50m");
});
