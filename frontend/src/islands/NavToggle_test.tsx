import { afterEach, expect, test } from "bun:test";
import {
  act,
  body,
  fireEvent,
  render,
  setupDom,
} from "@/src/test-utils/render.tsx";

setupDom({ browser: true });

const { default: NavToggle } = await import("./NavToggle.tsx");
const { closeNavDrawer } = await import("@/lib/nav.ts");

const realMatchMedia = globalThis.matchMedia;
let narrow = true;
let widthChanged: () => void = () => {};

afterEach(() => {
  act(closeNavDrawer);
  globalThis.matchMedia = realMatchMedia;
});

async function openDrawer() {
  narrow = true;
  globalThis.matchMedia = (() => ({
    get matches() {
      return narrow;
    },
    addEventListener: (_: string, cb: () => void) => {
      widthChanged = cb;
    },
    removeEventListener: () => {},
  })) as unknown as typeof globalThis.matchMedia;
  render(
    <>
      <div id="nav-drawer">
        <a href="/pods">Pods</a>
      </div>
      <div id="top-bar">
        <NavToggle />
      </div>
      <main />
    </>,
  );
  expect(toggle().getAttribute("aria-expanded")).toBe("false");
  await act(async () => {
    fireEvent.click(toggle());
  });
}

const toggle = () => body().getByLabelText("Toggle navigation panel");
const main = () => document.querySelector("main") as HTMLElement;
const nextTask = () => act(() => new Promise<void>((r) => setTimeout(r)));

test("the open drawer holds the keyboard, and Escape gives it back", async () => {
  await openDrawer();
  expect(toggle().getAttribute("aria-expanded")).toBe("true");
  expect(document.activeElement?.textContent).toBe("Pods");
  expect(main().hasAttribute("inert")).toBe(true);

  await act(async () => {
    fireEvent.keyDown(document, { key: "Escape" });
  });
  await nextTask();
  expect(main().hasAttribute("inert")).toBe(false);
  expect(document.activeElement).toBe(toggle());
});

test("growing past phone width closes the drawer without moving focus", async () => {
  await openDrawer();
  await act(async () => {
    narrow = false;
    widthChanged();
  });
  await nextTask();
  expect(main().hasAttribute("inert")).toBe(false);
  expect(document.activeElement?.textContent).toBe("Pods");
});
