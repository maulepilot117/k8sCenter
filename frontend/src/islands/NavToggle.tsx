import { useEffect, useRef, useState } from "react";
import {
  closeNavDrawer,
  NARROW,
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
  const [narrow, setNarrow] = useState(false);

  useEffect(() => {
    const query = globalThis.matchMedia(NARROW);
    const update = () => {
      setNarrow(query.matches);
      closeNavDrawer();
    };
    update();
    query.addEventListener("change", update);
    return () => query.removeEventListener("change", update);
  }, []);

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
    // The drawer covers these, so Tab must not reach them.
    const covered = document.querySelectorAll("main, #top-bar, #quick-actions");
    for (const el of covered) el.setAttribute("inert", "");
    root.setAttribute("data-nav-open", "");
    document.querySelector<HTMLElement>("#nav-drawer a")?.focus();
    document.addEventListener("keydown", onKey);
    scrim?.addEventListener("click", closeNavDrawer);
    return () => {
      root.removeAttribute("data-nav-open");
      document.removeEventListener("keydown", onKey);
      scrim?.removeEventListener("click", closeNavDrawer);
      for (const el of covered) el.removeAttribute("inert");
      // After the Escape press finishes: its other listeners blur. A screen
      // that grew wide keeps the drawer's columns, and the focus in them.
      if (globalThis.matchMedia(NARROW).matches) {
        setTimeout(() => button?.focus());
      }
    };
  }, [drawerOpen]);

  return (
    <button
      ref={buttonRef}
      type="button"
      onClick={toggleNav}
      title="Toggle navigation"
      aria-label="Toggle navigation panel"
      aria-expanded={narrow ? drawerOpen : !collapsed}
      aria-controls="nav-drawer"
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
