import { useEffect, useRef, useState } from "react";
import { initAnimationPrefs } from "@/lib/animation-prefs.ts";
import { useAuth } from "@/lib/auth.ts";
import { useNamespaces } from "@/lib/hooks/use-namespaces.ts";
import { initTheme } from "@/lib/themes.ts";
import ClusterSwitcher from "@/src/islands/ClusterSwitcher.tsx";
import ElevatedIndicator from "@/src/islands/ElevatedIndicator.tsx";
import NavToggle from "@/src/islands/NavToggle.tsx";
import NotificationBell from "@/src/islands/NotificationBell.tsx";
import ThemeToggle from "@/src/islands/ThemeToggle.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { prefetchConversation } from "@/src/lib/load-conversation.ts";
import { selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

// Only the palette builds the index with the current user's permissions.
function preloadCommands() {
  void import("../lib/command-index.ts").catch(() => {});
}

export default function TopBarV2() {
  const {
    user: userSignal,
    logout,
    fetchCurrentUser,
    refreshPermissions,
  } = useAuth();
  const [namespaces] = useNamespaces();
  const user = useSignalValue(userSignal);
  const namespace = useSignalValue(selectedNamespace);
  const isClient = useIsClient();
  const aiEnabled = isClient && user?.aiEnabled === true;
  const [showUserMenu, setShowUserMenu] = useState(false);
  const menuRef = useRef<HTMLDivElement>(null);

  // Initialize theme and animation prefs on mount
  useEffect(() => {
    if (!IS_BROWSER) return;
    initTheme();
    initAnimationPrefs();
  }, []);

  // Load user info on mount. Always attempt — fetchCurrentUser handles
  // the token refresh flow internally (httpOnly cookie → new access token).
  // Scope RBAC to the restored namespace so a persisted selection loads with
  // matching permissions rather than the unscoped/default view.
  useEffect(() => {
    if (!IS_BROWSER) return;
    const ns = selectedNamespace.value;
    fetchCurrentUser(ns !== "all" ? ns : undefined);
  }, [fetchCurrentUser]);

  // Close user menu on outside click
  useEffect(() => {
    if (!IS_BROWSER) return;
    const handleClickOutside = (e: MouseEvent) => {
      if (menuRef.current && !menuRef.current.contains(e.target as Node)) {
        setShowUserMenu(false);
      }
    };
    document.addEventListener("mousedown", handleClickOutside);
    return () => document.removeEventListener("mousedown", handleClickOutside);
  }, []);

  const displayName = user?.username ?? "User";
  const userRole = user?.roles?.[0] ?? "user";

  return (
    <header
      className="glass-bar-host flex min-w-0 items-center justify-between gap-3 px-4 max-md:flex-wrap max-md:content-center max-md:gap-2"
      style={{
        height: "var(--topbar-height, 56px)",
        borderBottom: "1px solid var(--glass-border)",
        // Clip horizontally only. `overflow: hidden` made the bar a scroll
        // container: its dropdowns were cut to the bar's height, and focusing
        // an opened list scrolled every control out of view. `clip` on one
        // axis leaves the other visible and is never scrollable.
        overflowX: "clip",
      }}
    >
      {/* Left section: NavToggle + Cluster + Namespace + Search */}
      {/* On narrow screens both sections dissolve into one wrapping row:
          controls first, then cluster, namespace and any step-up window. */}
      <div className="flex min-w-0 items-center gap-3 max-md:contents">
        {/* Collapse/expand the secondary nav panel */}
        <NavToggle />

        {/* Cluster switcher */}
        <div className="hidden basis-full max-md:order-1 max-md:block" />
        <div className="min-w-0 max-md:order-1">
          <ClusterSwitcher />
        </div>

        {/* Namespace selector */}
        <select
          aria-label="Select namespace"
          className="min-w-0 max-md:order-1 max-md:flex-1"
          // Restored from storage in the browser, so the server markup shows
          // the placeholder and the client then shows the restored selection.
          value={isClient ? namespace : "all"}
          onChange={(e) => {
            const ns = e.currentTarget.value;
            selectedNamespace.value = ns;
            if (ns && ns !== "all") {
              refreshPermissions(ns);
            }
          }}
          style={{
            background: "var(--bg-elevated)",
            color: "var(--text-primary)",
            border: "1px solid var(--border-subtle)",
            borderRadius: "6px",
            padding: "4px 8px",
            fontSize: "13px",
            outline: "none",
            cursor: "pointer",
          }}
        >
          <option value="all">All namespaces</option>
          {namespaces.map((ns) => (
            <option key={ns} value={ns}>
              {ns}
            </option>
          ))}
        </select>

        {/* Search trigger */}
        <button
          type="button"
          aria-label="Search"
          onFocus={preloadCommands}
          onPointerEnter={preloadCommands}
          className="flex items-center gap-2 md:min-w-[180px] max-md:mr-auto"
          onClick={() => {
            globalThis.dispatchEvent(new CustomEvent("open-command-palette"));
          }}
          style={{
            padding: "4px 12px",
            borderRadius: "6px",
            background: "var(--bg-elevated)",
            border: "1px solid var(--border-subtle)",
            color: "var(--text-muted)",
            fontSize: "13px",
            cursor: "pointer",
          }}
        >
          <svg
            width="14"
            height="14"
            viewBox="0 0 20 20"
            fill="none"
            stroke="currentColor"
            strokeWidth="2"
            strokeLinecap="round"
          >
            <circle cx="9" cy="9" r="6" />
            <path d="M13.5 13.5L17 17" />
          </svg>
          <span className={aiEnabled ? "max-sm:hidden" : undefined}>
            Search
          </span>
          <span
            className="max-md:hidden"
            style={{
              marginLeft: "auto",
              fontSize: "11px",
              opacity: 0.5,
              border: "1px solid var(--border-subtle)",
              borderRadius: "3px",
              padding: "1px 4px",
            }}
          >
            /
          </span>
        </button>
      </div>

      {/* Right section: elevated window + assistant + theme + notifications + user */}
      <div className="flex shrink-0 items-center gap-2 max-md:contents">
        {/* Open step-up window, when there is one */}
        <div className="max-md:order-1">
          <ElevatedIndicator />
        </div>

        {aiEnabled && (
          <button
            type="button"
            aria-label="AI assistant"
            onPointerEnter={prefetchConversation}
            onFocus={prefetchConversation}
            aria-keyshortcuts="Control+Shift+A Meta+Shift+A"
            aria-haspopup="dialog"
            title="AI assistant (Ctrl/⌘ + Shift + A)"
            className="flex size-9 cursor-pointer items-center justify-center rounded-[9px] border border-border-subtle bg-elevated text-text-secondary hover:text-accent"
            onClick={() =>
              window.dispatchEvent(new CustomEvent("kc:ai-assistant"))
            }
          >
            <svg
              aria-hidden="true"
              width="18"
              height="18"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.8"
              strokeLinecap="round"
              strokeLinejoin="round"
            >
              <path d="M12 4H6a3 3 0 0 0-3 3v14l5-4h10a3 3 0 0 0 3-3v-3" />
              <path d="M18 2q.5 3.5 4 4-3.5.5-4 4-.5-3.5-4-4 3.5-.5 4-4ZM7 10h4m-4 3h8" />
            </svg>
          </button>
        )}

        {/* Light / dark */}
        <ThemeToggle />

        {/* Notification bell */}
        <NotificationBell />

        {/* Divider */}
        <div
          className={aiEnabled ? "max-sm:hidden" : undefined}
          style={{
            width: "1px",
            height: "20px",
            background: "var(--border-subtle)",
          }}
        />

        {/* User avatar + dropdown */}
        <div style={{ position: "relative" }} ref={menuRef}>
          <button
            type="button"
            aria-label="Account menu"
            aria-expanded={showUserMenu}
            aria-haspopup="true"
            onClick={() => {
              setShowUserMenu((open) => !open);
            }}
            style={{
              display: "flex",
              alignItems: "center",
              gap: "8px",
              padding: "4px 8px",
              borderRadius: "6px",
              background: "transparent",
              border: "none",
              color: "var(--text-primary)",
              cursor: "pointer",
              fontSize: "13px",
            }}
          >
            <span
              style={{
                width: "28px",
                height: "28px",
                borderRadius: "50%",
                background: "var(--accent)",
                color: "var(--bg-base)",
                display: "flex",
                alignItems: "center",
                justifyContent: "center",
                fontSize: "12px",
                fontWeight: 500,
                flexShrink: 0,
              }}
            >
              {displayName.charAt(0).toUpperCase()}
            </span>
            <svg
              width="12"
              height="12"
              viewBox="0 0 16 16"
              fill="currentColor"
              style={{ opacity: 0.5 }}
            >
              <path d="M4 6l4 4 4-4" />
            </svg>
          </button>

          {showUserMenu && (
            <div
              style={{
                position: "absolute",
                right: 0,
                top: "calc(100% + 4px)",
                width: "200px",
                background: "var(--bg-elevated)",
                border: "1px solid var(--border-primary)",
                borderRadius: "8px",
                boxShadow: "0 4px 16px rgba(0,0,0,0.3)",
                zIndex: 100,
                overflow: "hidden",
              }}
            >
              {/* User info */}
              <div
                style={{
                  padding: "12px 16px",
                  borderBottom: "1px solid var(--border-subtle)",
                }}
              >
                <div
                  style={{
                    fontSize: "13px",
                    fontWeight: 500,
                    color: "var(--text-primary)",
                  }}
                >
                  {displayName}
                </div>
                <div
                  style={{
                    fontSize: "11px",
                    color: "var(--text-muted)",
                    marginTop: "2px",
                  }}
                >
                  {userRole}
                </div>
              </div>

              {/* The account page: a local account's own passkeys (R8). */}
              {user?.provider === "local" && (
                <a
                  href="/account"
                  style={{
                    display: "flex",
                    alignItems: "center",
                    gap: "8px",
                    width: "100%",
                    padding: "10px 16px",
                    color: "var(--text-secondary)",
                    fontSize: "13px",
                    textDecoration: "none",
                    borderBottom: "1px solid var(--border-subtle)",
                  }}
                >
                  <svg
                    width="14"
                    height="14"
                    viewBox="0 0 16 16"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="1.5"
                    aria-hidden="true"
                  >
                    <circle cx="8" cy="5.5" r="2.5" />
                    <path d="M3 14c0-2.8 2.2-5 5-5s5 2.2 5 5" />
                  </svg>
                  Account
                </a>
              )}

              {/* Sign out */}
              <button
                type="button"
                onClick={async () => {
                  await logout();
                  globalThis.location.href = "/login";
                }}
                style={{
                  display: "flex",
                  alignItems: "center",
                  gap: "8px",
                  width: "100%",
                  padding: "10px 16px",
                  background: "transparent",
                  border: "none",
                  color: "var(--text-secondary)",
                  fontSize: "13px",
                  cursor: "pointer",
                  textAlign: "left",
                }}
              >
                <svg
                  width="14"
                  height="14"
                  viewBox="0 0 16 16"
                  fill="none"
                  stroke="currentColor"
                  strokeWidth="1.5"
                >
                  <path d="M6 14H3a1 1 0 01-1-1V3a1 1 0 011-1h3M11 11l3-3-3-3M14 8H6" />
                </svg>
                Sign out
              </button>
            </div>
          )}
        </div>
      </div>
    </header>
  );
}
