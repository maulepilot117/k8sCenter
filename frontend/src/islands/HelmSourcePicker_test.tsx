import { afterAll, expect, test } from "bun:test";
import "react";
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

const { default: HelmSourcePicker } = await import("./HelmSourcePicker.tsx");

afterAll(() => {
  globalThis.fetch = bunFetch;
});

interface Put {
  path: string;
  body: Record<string, unknown>;
}

function mockFetch(puts: Put[]) {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const path = String(input);
    if (init?.method === "PUT") {
      puts.push({ path, body: JSON.parse(String(init.body)) });
      return json({ status: "pending", updateAvailable: false });
    }
    return json([]);
  }) as unknown as typeof fetch;
}

const CANDIDATES = [
  {
    ref: "bitnami/nginx",
    displayName: "nginx",
    publisher: "Bitnami",
    verified: true,
  },
  {
    ref: "other/nginx",
    displayName: "nginx",
    publisher: "Other",
    verified: false,
  },
];

function open() {
  render(
    <HelmSourcePicker
      namespace="team-a"
      name="web"
      chart="nginx"
      candidates={CANDIDATES}
      onSaved={() => {}}
      onClose={() => {}}
    />,
  );
}

test("saving a candidate PUTs kind artifacthub with its ref", async () => {
  const puts: Put[] = [];
  mockFetch(puts);
  open();
  fireEvent.click(body().getByLabelText(/Bitnami/));
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Save" }));
  });
  await waitFor(() => expect(puts.length).toBe(1));
  expect(puts[0].path).toContain("/v1/helm/releases/team-a/web/source");
  expect(puts[0].body).toEqual({ kind: "artifacthub", ref: "bitnami/nginx" });
});

test("a repository URL PUTs kind repo", async () => {
  const puts: Put[] = [];
  mockFetch(puts);
  open();
  fireEvent.change(body().getByLabelText("Repository URL"), {
    target: { value: "https://charts.example.com" },
  });
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Save" }));
  });
  await waitFor(() => expect(puts.length).toBe(1));
  expect(puts[0].body).toEqual({
    kind: "repo",
    ref: "https://charts.example.com",
  });
});
