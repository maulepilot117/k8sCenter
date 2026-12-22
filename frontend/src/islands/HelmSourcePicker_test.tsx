import { afterAll, expect, test } from "bun:test";
import { useState } from "react";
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
    if (path.includes("/v1/helm/repositories"))
      return json([
        { id: 7, name: "acme", kind: "http", url: "https://charts.acme.test" },
      ]);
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

function Harness({ onClose }: { onClose: () => void }) {
  const [shown, setShown] = useState(false);
  return (
    <>
      <button type="button" onClick={() => setShown(true)}>
        Opener
      </button>
      {shown && (
        <HelmSourcePicker
          namespace="team-a"
          name="web"
          chart="nginx"
          candidates={CANDIDATES}
          onSaved={() => {}}
          onClose={() => {
            onClose();
            setShown(false);
          }}
        />
      )}
    </>
  );
}

test("opening focuses the search input; Escape closes; focus returns to the opener", async () => {
  mockFetch([]);
  let closed = 0;
  render(<Harness onClose={() => closed++} />);
  const opener = body().getByText("Opener");
  opener.focus();
  fireEvent.click(opener);
  await waitFor(() =>
    expect(document.activeElement).toBe(
      body().getByLabelText("Search Artifact Hub"),
    ),
  );
  fireEvent.keyDown(document.activeElement as Element, { key: "Escape" });
  await waitFor(() => expect(closed).toBe(1));
  await waitFor(() => expect(document.activeElement).toBe(opener));
});

test("Tab from the last control wraps to the first inside the dialog", async () => {
  mockFetch([]);
  open();
  fireEvent.click(body().getByLabelText(/Bitnami/));
  const dialog = body().getByRole("dialog") as HTMLElement;
  const focusable = dialog.querySelectorAll<HTMLElement>("input, button");
  const last = focusable[focusable.length - 1]; // Save, enabled once picked
  last.focus();
  fireEvent.keyDown(last, { key: "Tab" });
  expect(document.activeElement).toBe(focusable[0]);
});

test("verified candidates carry a badge and a search hit that is a candidate is not repeated", async () => {
  globalThis.fetch = (async () =>
    json([
      {
        ref: "bitnami/nginx",
        repo: { displayName: "Bitnami", verified: true },
        version: "1",
      },
      {
        ref: "third/nginx",
        repo: { displayName: "Third", verified: false },
        version: "2",
      },
    ])) as unknown as typeof fetch;
  open();
  expect(body().getByText("Verified")).toBeTruthy();
  await waitFor(() => body().getByLabelText(/third\/nginx/), { timeout: 2000 });
  expect(body().getAllByLabelText(/bitnami\/nginx/).length).toBe(1);
});

test("a search pick hidden by a new query is not saved", async () => {
  const puts: Put[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === "PUT") {
      puts.push({ path: String(input), body: JSON.parse(String(init.body)) });
      return json({ status: "pending", updateAvailable: false });
    }
    const ref = String(input).includes("redis") ? "third/redis" : "third/nginx";
    return json([
      { ref, repo: { displayName: "Third", verified: false }, version: "1" },
    ]);
  }) as unknown as typeof fetch;
  open();
  await waitFor(() => body().getByLabelText(/third\/nginx/), { timeout: 2000 });
  fireEvent.click(body().getByLabelText(/third\/nginx/));
  fireEvent.change(body().getByLabelText("Search Artifact Hub"), {
    target: { value: "redis" },
  });
  await waitFor(() => body().getByLabelText(/third\/redis/), { timeout: 2000 });
  const save = body().getByRole("button", {
    name: "Save",
  }) as HTMLButtonElement;
  expect(save.disabled).toBe(true);
  await act(async () => {
    fireEvent.click(save);
  });
  expect(puts.length).toBe(0);
});

test("a server error shows its detail", async () => {
  globalThis.fetch = (async (_i: RequestInfo | URL, init?: RequestInit) =>
    init?.method === "PUT"
      ? new Response(
          JSON.stringify({
            error: {
              code: 400,
              message: "repo URL must be https",
            },
          }),
          { status: 400, headers: { "Content-Type": "application/json" } },
        )
      : json([])) as unknown as typeof fetch;
  open();
  fireEvent.change(body().getByLabelText("Repository URL"), {
    target: { value: "http://x.example" },
  });
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Save" }));
  });
  await waitFor(() => body().getByText("repo URL must be https"));
});

test("a plain-HTTP repository URL notes the NetworkPolicy port", () => {
  mockFetch([]);
  open();
  const note = /need egress on port 80/;
  expect(body().queryByText(note)).toBeNull();
  fireEvent.change(body().getByLabelText("Repository URL"), {
    target: { value: "http://charts.example.com" },
  });
  expect(body().getByText(note)).toBeTruthy();
  fireEvent.change(body().getByLabelText("Repository URL"), {
    target: { value: "https://charts.example.com" },
  });
  expect(body().queryByText(note)).toBeNull();
});

test("picker links a repository by id", async () => {
  const puts: Put[] = [];
  mockFetch(puts);
  open();
  fireEvent.click(body().getByRole("tab", { name: "Repository" }));
  fireEvent.click(await body().findByLabelText(/acme/));
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Save" }));
  });
  await waitFor(() => expect(puts.length).toBe(1));
  expect(puts[0].body).toEqual({ kind: "repository", ref: "7" });
});

test("picker links an OCI reference", async () => {
  const puts: Put[] = [];
  mockFetch(puts);
  open();
  fireEvent.click(body().getByRole("tab", { name: "Repository" }));
  fireEvent.change(body().getByLabelText("OCI reference"), {
    target: { value: "oci://ghcr.io/acme/charts/web" },
  });
  await act(async () => {
    fireEvent.click(body().getByRole("button", { name: "Save" }));
  });
  await waitFor(() => expect(puts.length).toBe(1));
  expect(puts[0].body).toEqual({
    kind: "oci",
    ref: "oci://ghcr.io/acme/charts/web",
  });
});

test("repositories still loading are not reported as none", async () => {
  globalThis.fetch = (() =>
    new Promise<Response>(() => {})) as unknown as typeof fetch;
  render(
    <HelmSourcePicker
      namespace="team-a"
      name="web"
      chart="nginx"
      candidates={[]}
      onSaved={() => {}}
      onClose={() => {}}
    />,
  );
  fireEvent.click(body().getByRole("tab", { name: "Repository" }));
  body().getByText("Loading…");
  expect(body().queryByText(/No repositories yet/)).toBeNull();
});
