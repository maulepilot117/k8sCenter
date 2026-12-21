import { useEffect, useRef, useState } from "react";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface QuickAction {
  label: string;
  href: string;
  icon: string;
}

const ACTIONS: QuickAction[] = [
  {
    label: "New Deployment",
    href: "/workloads/deployments/new",
    icon: "M12 2L2 7l10 5 10-5-10-5zM2 17l10 5 10-5M2 12l10 5 10-5",
  },
  {
    label: "New Service",
    href: "/networking/services/new",
    icon: "M21 12a9 9 0 01-9 9m9-9a9 9 0 00-9-9m9 9H3m9 9a9 9 0 01-9-9m9 9c-1.657 0-3-4.03-3-9s1.343-9 3-9m0 18c1.657 0 3-4.03 3-9s-1.343-9-3-9",
  },
  {
    label: "Apply YAML",
    href: "/tools/yaml-apply",
    icon: "M16 18l2-2-2-2M8 18l-2-2 2-2M12 10l-2 8",
  },
];

export default function QuickActionsFab() {
  const [expanded, setExpanded] = useState(false);
  const isClient = useIsClient();
  const rootRef = useRef<HTMLDivElement>(null);
  const buttonRef = useRef<HTMLButtonElement>(null);

  // Close like the other chrome menus do: on a press outside the FAB, or on
  // Escape. Focus goes back to the button only when it was inside the FAB, so
  // an Escape that dismisses another component (the command palette, a
  // dialog) leaves that component's focus handling alone.
  useEffect(() => {
    if (!expanded) return;
    const onPointerDown = (e: MouseEvent) => {
      if (!rootRef.current?.contains(e.target as Node)) setExpanded(false);
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      const hadFocus = rootRef.current?.contains(document.activeElement);
      setExpanded(false);
      if (hadFocus) buttonRef.current?.focus();
    };
    document.addEventListener("mousedown", onPointerDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onPointerDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [expanded]);

  if (!isClient) return null;

  function toggle() {
    setExpanded((prev) => !prev);
  }

  function close() {
    setExpanded(false);
  }

  return (
    <div ref={rootRef} style={{ position: "relative" }}>
      <button
        ref={buttonRef}
        type="button"
        onClick={toggle}
        style={{
          width: "36px",
          height: "36px",
          borderRadius: "9px",
          background: "var(--bg-elevated)",
          color: "var(--text-secondary)",
          border: "1px solid var(--border-subtle)",
          cursor: "pointer",
          display: "flex",
          alignItems: "center",
          justifyContent: "center",
        }}
        aria-expanded={expanded}
        aria-label={expanded ? "Close quick actions" : "Open quick actions"}
      >
        <svg
          width="16"
          height="16"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.8"
          strokeLinecap="round"
          strokeLinejoin="round"
          style={{
            transition: "transform 0.2s ease",
            transform: expanded ? "rotate(45deg)" : "rotate(0deg)",
          }}
        >
          <path d="M12 5v14M5 12h14" />
        </svg>
      </button>

      {/* Action items — ONE glass panel wrapping all items: a per-item
          glass-elevated class would stack N backdrop-filter layers. */}
      {expanded && (
        <div
          className="glass-elevated"
          style={{
            position: "absolute",
            right: 0,
            top: "calc(100% + 8px)",
            zIndex: 100,
            display: "flex",
            flexDirection: "column",
            gap: "2px",
            alignItems: "stretch",
            padding: "4px",
            borderRadius: "12px",
          }}
        >
          {ACTIONS.map((action) => (
            <a
              key={action.label}
              href={action.href}
              onClick={close}
              style={{
                display: "flex",
                alignItems: "center",
                gap: "8px",
                padding: "8px 12px",
                borderRadius: "8px",
                color: "var(--text-primary)",
                fontSize: "13px",
                fontWeight: 500,
                textDecoration: "none",
                whiteSpace: "nowrap",
                transition: "background 0.15s ease",
              }}
              onMouseEnter={(e) => {
                (e.currentTarget as HTMLElement).style.background =
                  "var(--bg-hover)";
              }}
              onMouseLeave={(e) => {
                (e.currentTarget as HTMLElement).style.background =
                  "transparent";
              }}
            >
              <svg
                width="16"
                height="16"
                viewBox="0 0 24 24"
                fill="none"
                stroke="var(--text-muted)"
                strokeWidth="1.8"
                strokeLinecap="round"
                strokeLinejoin="round"
              >
                <path d={action.icon} />
              </svg>
              {action.label}
            </a>
          ))}
        </div>
      )}
    </div>
  );
}
