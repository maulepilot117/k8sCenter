import { useEffect, useRef } from "react";
import {
  closeNavDrawer,
  navCollapsed,
  navDrawerOpen,
  toggleNav,
} from "@/lib/nav.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

// Drop this into TopBarV2's LEFT cluster, before the breadcrumb.
// Shows the secondary nav when it's been collapsed; turns accent when active.
export default function NavToggle() {
  const collapsed = useSignalValue(navCollapsed);
  const drawerOpen = useSignalValue(navDrawerOpen);
  const buttonRef = useRef<HTMLButtonElement>(null);

  // ChromeLayout is static markup, so the drawer's state reaches it as an
  // attribute on <html>.
  useEffect(() => {
    if (!drawerOpen) return;
    const root = document.documentElement;
    const button = buttonRef.current;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") closeNavDrawer();
    };
    const scrim = document.getElementById("nav-scrim");
    const desktop = globalThis.matchMedia("(min-width: 768px)");
    root.setAttribute("data-nav-open", "");
    document.querySelector<HTMLElement>("#nav-drawer a")?.focus();
    document.addEventListener("keydown", onKey);
    scrim?.addEventListener("click", closeNavDrawer);
    desktop.addEventListener("change", closeNavDrawer);
    return () => {
      root.removeAttribute("data-nav-open");
      document.removeEventListener("keydown", onKey);
      scrim?.removeEventListener("click", closeNavDrawer);
      desktop.removeEventListener("change", closeNavDrawer);
      // After the Escape press finishes: its other listeners blur.
      setTimeout(() => button?.focus());
    };
  }, [drawerOpen]);

  return (
    <button
      ref={buttonRef}
      type="button"
      onClick={toggleNav}
      title="Toggle navigation"
      aria-label="Toggle navigation panel"
      style={{
        width: "36px",
        height: "36px",
        borderRadius: "9px",
        display: "flex",
        alignItems: "center",
        justifyContent: "center",
        border: "1px solid var(--border-subtle)",
        background: "var(--bg-elevated)",
        color: collapsed ? "var(--accent)" : "var(--text-secondary)",
        cursor: "pointer",
        flexShrink: 0,
      }}
    >
      <svg
        width="16"
        height="16"
        viewBox="0 0 20 20"
        fill="none"
        stroke="currentColor"
        strokeWidth="1.6"
        strokeLinecap="round"
        strokeLinejoin="round"
      >
        <rect x="3" y="4" width="14" height="12" rx="2" />
        <path d="M8 4v12" />
      </svg>
    </button>
  );
}
