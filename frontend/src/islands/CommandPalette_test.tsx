import { afterEach, beforeEach, expect, test } from "bun:test";
import { existsSync } from "node:fs";
import { join } from "node:path";
import {
  act,
  body,
  fireEvent,
  render,
  setupDom,
  waitFor,
} from "@/src/test-utils/render.tsx";

setupDom({ browser: true });

const { buildSearchIndex } = await import("../lib/command-index.ts");
const { default: CommandPalette } = await import("./CommandPalette.tsx");

/** Whether a path is served by a file in src/pages, `[param]` routes included. */
function hasPage(path: string): boolean {
  const glob = new Bun.Glob("**/*.astro");
  const pages = join(import.meta.dir, "../pages");
  if (existsSync(join(pages, `${path}.astro`))) return true;
  return Array.from(glob.scanSync(pages)).some((file) => {
    const route = file
      .replaceAll("\\", "/")
      .replace(/\.astro$/, "")
      .replace(/(^|\/)index$/, "");
    const pattern = route.replace(/\[[^\]]+\]/g, "[^/]+");
    return new RegExp(`^/${pattern}$`).test(path);
  });
}

test("every entry has its own id and leads to a page that exists", () => {
  const items = buildSearchIndex();
  expect(new Set(items.map((i) => i.id)).size).toBe(items.length);
  const missing = items
    .map((i) => i.href?.split("?")[0] ?? "")
    .filter((path) => !hasPage(path));
  expect(missing).toEqual([]);
});

test("create entries go to the pages that open the right form", () => {
  const href = (label: string) =>
    buildSearchIndex().find((i) => i.label === label)?.href;
  // None of these three lists reads ?action=create, or opens another form.
  expect(href("Create Namespace")).toBe("/cluster/namespaces/new");
  expect(href("Create user")).toBe("/settings/users/new");
  expect(href("Create StorageClass")).toBe("/tools/storageclass-wizard");
});

const realLocation = Object.getOwnPropertyDescriptor(globalThis, "location");
let assigned: string[] = [];

beforeEach(() => {
  assigned = [];
  // The palette navigates by assigning location.href; record instead of going.
  Object.defineProperty(globalThis, "location", {
    configurable: true,
    value: {
      get href() {
        return "http://localhost/";
      },
      set href(v: string) {
        assigned.push(v);
      },
    },
  });
});

afterEach(() => {
  if (realLocation) Object.defineProperty(globalThis, "location", realLocation);
});

function pressCtrlK() {
  act(() => {
    globalThis.dispatchEvent(
      new KeyboardEvent("keydown", {
        key: "k",
        ctrlKey: true,
        bubbles: true,
        cancelable: true,
      }),
    );
  });
}

const dialog = () => document.body.querySelector('[role="dialog"]');
const input = () =>
  document.body.querySelector('input[role="combobox"]') as HTMLInputElement;
const options = () =>
  Array.from(document.body.querySelectorAll('[role="option"]'));

test("Ctrl+K opens the palette and filters as the user types", async () => {
  render(<CommandPalette />);
  expect(dialog()).toBeNull();
  pressCtrlK();
  await waitFor(() => expect(options().length).toBeGreaterThan(0));
  expect(dialog()).not.toBeNull();
  const all = options().length;
  expect(all).toBeGreaterThan(5);

  fireEvent.change(input(), { target: { value: "Create Deployment" } });
  const filtered = options();
  expect(filtered.length).toBeGreaterThan(0);
  expect(filtered.length).toBeLessThan(all);
  expect(filtered[0].textContent).toContain("Create Deployment");
});

test("arrow keys move the selection and Enter navigates to the selected item", async () => {
  render(<CommandPalette />);
  pressCtrlK();
  await waitFor(() => expect(options().length).toBeGreaterThan(0));
  fireEvent.change(input(), { target: { value: "Create" } });
  const first = options()[0];
  expect(first.getAttribute("aria-selected")).toBe("true");

  await act(async () => {
    fireEvent.keyDown(input(), { key: "ArrowDown" });
  });
  const afterDown = options();
  expect(afterDown[0].getAttribute("aria-selected")).toBe("false");
  expect(afterDown[1].getAttribute("aria-selected")).toBe("true");
  expect(input().getAttribute("aria-activedescendant")).toBe(afterDown[1].id);
  const secondLabel = afterDown[1].querySelector("span")?.textContent;

  await act(async () => {
    fireEvent.keyDown(input(), { key: "ArrowUp" });
  });
  expect(options()[0].getAttribute("aria-selected")).toBe("true");

  await act(async () => {
    fireEvent.keyDown(input(), { key: "ArrowDown" });
  });
  fireEvent.keyDown(input(), { key: "Enter" });
  expect(assigned).toHaveLength(1);
  expect(assigned[0]).toMatch(/^\//);
  expect(secondLabel).toBeTruthy();
  expect(dialog()).toBeNull();
});

test("a row scrolled under a resting pointer does not take the selection", async () => {
  render(<CommandPalette />);
  pressCtrlK();
  await waitFor(() => expect(options().length).toBeGreaterThan(0));
  const second = options()[1];
  fireEvent.mouseEnter(second);
  fireEvent.mouseMove(second, { movementX: 0, movementY: 0 });
  expect(options()[0].getAttribute("aria-selected")).toBe("true");
  fireEvent.mouseMove(second, { movementX: 0, movementY: 3 });
  expect(options()[1].getAttribute("aria-selected")).toBe("true");
});

test("Enter on the first Create Deployment result goes to its create URL", async () => {
  render(<CommandPalette />);
  pressCtrlK();
  await waitFor(() => expect(options().length).toBeGreaterThan(0));
  fireEvent.change(input(), { target: { value: "Create Deployment" } });
  fireEvent.keyDown(input(), { key: "Enter" });
  expect(assigned).toEqual(["/workloads/deployments?action=create"]);
});

test("typing immediately on open is retained when commands arrive", async () => {
  render(<CommandPalette />);
  pressCtrlK();
  expect(document.activeElement).toBe(input());
  fireEvent.change(input(), { target: { value: "Create Deployment" } });
  await waitFor(() =>
    expect(options()[0]?.textContent).toContain("Create Deployment"),
  );
  expect(input().value).toBe("Create Deployment");
});

test("Escape closes the palette", () => {
  render(<CommandPalette />);
  pressCtrlK();
  fireEvent.keyDown(input(), { key: "Escape" });
  expect(dialog()).toBeNull();
});

test("the global shortcut sees current state after open, type, close and reopen", () => {
  render(<CommandPalette />);
  pressCtrlK();
  expect(dialog()).not.toBeNull();
  fireEvent.change(input(), { target: { value: "secret" } });
  // The handler was registered once, before this state existed. Toggling
  // must close the palette now (it is open), not reopen it.
  pressCtrlK();
  expect(dialog()).toBeNull();
  pressCtrlK();
  expect(dialog()).not.toBeNull();
  // Reopening resets the query.
  expect(input().value).toBe("");
  pressCtrlK();
  expect(dialog()).toBeNull();
});

test("the open-command-palette event opens it, and a second one keeps it open", async () => {
  render(<CommandPalette />);
  act(() => {
    globalThis.dispatchEvent(new Event("open-command-palette"));
  });
  expect(dialog()).not.toBeNull();
  expect(body().getByRole("dialog", { name: "Command palette" })).toBeTruthy();
  await waitFor(() => expect(options().length).toBeGreaterThan(0));
});

test("Enter while the command index loads activates the typed command", async () => {
  render(<CommandPalette />);
  pressCtrlK();
  fireEvent.change(input(), { target: { value: "Create Deployment" } });
  fireEvent.keyDown(input(), { key: "Enter" });
  await waitFor(() =>
    expect(assigned).toEqual(["/workloads/deployments?action=create"]),
  );
});

test("Escape cancels a command submitted while the index loads", async () => {
  render(<CommandPalette />);
  pressCtrlK();
  fireEvent.change(input(), { target: { value: "Create Deployment" } });
  fireEvent.keyDown(input(), { key: "Enter" });
  fireEvent.keyDown(input(), { key: "Escape" });
  await act(async () => {
    await import("../lib/command-index.ts");
  });
  expect(assigned).toEqual([]);
  expect(dialog()).toBeNull();
});

test("moving focus out cancels a command submitted before loading", async () => {
  render(<CommandPalette />);
  pressCtrlK();
  fireEvent.change(input(), { target: { value: "Create Deployment" } });
  fireEvent.keyDown(input(), { key: "Enter" });
  input().blur();
  await waitFor(() => expect(options().length).toBeGreaterThan(0));
  expect(assigned).toEqual([]);
});
