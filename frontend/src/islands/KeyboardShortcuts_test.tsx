import { expect, mock, test } from "bun:test";
import { act, render, setupDom } from "@/src/test-utils/render.tsx";

/**
 * The page shortcuts ("?" for help, "/" for search) must not fire while the
 * user is typing text. The YAML editor is a contenteditable element, not an
 * input, so typing either character there used to open the help or jump to
 * the search box.
 */
setupDom({ browser: true });

const { default: KeyboardShortcuts } = await import("./KeyboardShortcuts.tsx");
const { useAuth } = await import("@/lib/auth.ts");

function press(
  target: EventTarget,
  key: string,
  options: KeyboardEventInit = {},
) {
  const event = new KeyboardEvent("keydown", {
    ...options,
    key,
    bubbles: true,
    cancelable: true,
  });
  act(() => {
    target.dispatchEvent(event);
  });
  return event;
}

const helpOpen = () =>
  document.body.textContent?.includes("Keyboard shortcuts") ?? false;

test("only AI-enabled accounts get the assistant shortcut and help entry", () => {
  const { user } = useAuth();
  const original = user.value;
  const account = {
    id: "u1",
    username: "ada",
    provider: "local",
    kubernetesUsername: "ada",
    kubernetesGroups: [],
    roles: ["user"],
  };
  const open = mock(() => {});
  window.addEventListener("kc:ai-assistant", open);
  user.value = account;
  const view = render(<KeyboardShortcuts />);
  const chord = { ctrlKey: true, shiftKey: true };
  const field = document.createElement("textarea");
  const editor = document.createElement("div");
  editor.contentEditable = "true";
  document.body.append(field, editor);
  try {
    press(document.body, "?");
    expect(document.body.textContent).not.toContain("AI assistant");
    expect(press(document.body, "A", chord).defaultPrevented).toBe(false);
    act(() => {
      user.value = { ...account, aiEnabled: true };
    });
    expect(document.body.textContent).toContain("AI assistant");
    press(field, "A", chord);
    press(editor, "A", chord);
    press(document.body, "a", { ctrlKey: true });
    press(document.body, "A", { ...chord, altKey: true });
    press(document.body, "A", { ...chord, repeat: true });
    expect(open).not.toHaveBeenCalled();
    expect(press(document.body, "A", chord).defaultPrevented).toBe(true);
    expect(helpOpen()).toBe(false);
    press(document.body, "a", { metaKey: true, shiftKey: true });
    expect(open).toHaveBeenCalledTimes(2);
    act(() => {
      user.value = null;
    });
    press(document.body, "A", chord);
    expect(open).toHaveBeenCalledTimes(2);
  } finally {
    field.remove();
    editor.remove();
    view.unmount();
    window.removeEventListener("kc:ai-assistant", open);
    user.value = original;
  }
});

test("Escape handled by a panel preserves the restored focus", () => {
  render(<KeyboardShortcuts />);
  const trigger = document.createElement("button");
  document.body.appendChild(trigger);
  document.body.addEventListener(
    "keydown",
    (event) => {
      event.preventDefault();
      trigger.focus();
    },
    { once: true },
  );
  press(document.body, "Escape");
  expect(document.activeElement).toBe(trigger);
  trigger.remove();
});

test("? opens the help from the page", () => {
  render(<KeyboardShortcuts />);
  press(document.body, "?");
  expect(helpOpen()).toBe(true);
});

test("? toggles the help closed again on a second press", () => {
  render(<KeyboardShortcuts />);
  press(document.body, "?");
  expect(helpOpen()).toBe(true);
  press(document.body, "?");
  expect(helpOpen()).toBe(false);
  press(document.body, "?");
  expect(helpOpen()).toBe(true);
});

test("Escape closes the help and blurs the focused element", () => {
  render(<KeyboardShortcuts />);
  const button = document.createElement("button");
  document.body.appendChild(button);
  button.focus();
  press(document.body, "?");
  expect(helpOpen()).toBe(true);
  expect(document.activeElement).toBe(button);

  press(document.body, "Escape");
  expect(helpOpen()).toBe(false);
  expect(document.activeElement).not.toBe(button);
});

test("/ focuses the search input and prevents the default", () => {
  render(<KeyboardShortcuts />);
  const search = document.createElement("input");
  search.setAttribute("data-search-input", "");
  document.body.appendChild(search);

  const event = press(document.body, "/");
  expect(document.activeElement).toBe(search);
  expect(event.defaultPrevented).toBe(true);
});

test("? typed in a contenteditable editor stays in the editor", () => {
  render(<KeyboardShortcuts />);
  const editor = document.createElement("div");
  editor.contentEditable = "true";
  const line = document.createElement("div");
  editor.appendChild(line);
  document.body.appendChild(editor);

  press(line, "?");
  expect(helpOpen()).toBe(false);
});

test("? typed in an input does not open the help", () => {
  render(<KeyboardShortcuts />);
  const field = document.createElement("input");
  document.body.appendChild(field);
  press(field, "?");
  expect(helpOpen()).toBe(false);
});

test("a key already handled closer to the target is left alone", () => {
  render(<KeyboardShortcuts />);
  const swallow = (e: Event) => e.preventDefault();
  document.body.addEventListener("keydown", swallow);
  press(document.body, "?");
  document.body.removeEventListener("keydown", swallow);
  expect(helpOpen()).toBe(false);
});
