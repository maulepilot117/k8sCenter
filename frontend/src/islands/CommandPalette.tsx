import {
  type KeyboardEvent as ReactKeyboardEvent,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { useAuth } from "@/lib/auth.ts";
import { fuzzySearch, type SearchItem } from "@/lib/fuzzy-search.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

type IndexBuilder = typeof import("../lib/command-index.ts").buildSearchIndex;

const TYPE_LABELS: Record<string, string> = {
  action: "Quick actions",
  resource: "Resources",
  navigation: "Navigation",
};

const TYPE_ORDER: string[] = ["action", "resource", "navigation"];

export default function CommandPalette() {
  const isClient = useIsClient();
  const [open, setOpen] = useState(false);
  const [buildIndex, setBuildIndex] = useState<IndexBuilder | null>(null);
  const [failed, setFailed] = useState(false);
  // Mount the input immediately so the first keystrokes survive a cold
  // chunk fetch. The module holds no user state or authorization decisions.
  useEffect(() => {
    if (!open || buildIndex) return;
    let active = true;
    setFailed(false);
    void import("../lib/command-index.ts").then(
      (module) => {
        if (active) setBuildIndex(() => module.buildSearchIndex);
      },
      () => {
        if (active) setFailed(true);
      },
    );
    return () => {
      active = false;
    };
  }, [open, buildIndex]);
  const [query, setQuery] = useState("");
  const [requestedIndex, setSelectedIndex] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);

  const user = useSignalValue(useAuth().user);
  const pendingSubmit = useRef<{ user: typeof user; query: string } | null>(
    null,
  );
  const admin = isClient && !!user?.roles?.includes("admin");
  const aiEnabled = isClient && user?.aiEnabled === true;
  const searchIndex = useMemo(
    () => (open && buildIndex ? buildIndex(admin, aiEnabled) : []),
    [open, buildIndex, admin, aiEnabled],
  );

  const { grouped, flatResults } = useMemo(() => {
    const results = open ? fuzzySearch(searchIndex, query) : [];
    // Group results by type in defined order
    const groups: { type: string; items: SearchItem[] }[] = [];
    for (const type of TYPE_ORDER) {
      const items = results.filter((r) => r.type === type);
      if (items.length > 0) {
        groups.push({ type, items });
      }
    }
    // Flat list for keyboard navigation
    return { grouped: groups, flatResults: groups.flatMap((g) => g.items) };
  }, [open, searchIndex, query]);

  // Navigation keys can arrive before the first chunk. Clamp the requested
  // position only when the result count is known.
  const selectedIndex = Math.max(
    0,
    Math.min(requestedIndex, flatResults.length - 1),
  );

  useEffect(() => {
    if (open) inputRef.current?.focus();
  }, [open]);

  function openPalette() {
    pendingSubmit.current = null;
    setOpen(true);
    setQuery("");
    setSelectedIndex(0);
    inputRef.current?.focus();
  }

  function closePalette() {
    pendingSubmit.current = null;
    setOpen(false);
    setQuery("");
  }

  function selectItem(item: SearchItem) {
    closePalette();
    if (item.action) {
      item.action();
    } else if (item.href) {
      globalThis.location.href = item.href;
    }
  }

  // The listeners below are registered once; they reach the current open
  // state and actions through this ref.
  const latest = useLatest({ open, openPalette, closePalette, selectItem });
  useEffect(() => {
    const pending = pendingSubmit.current;
    if (!pending || (!buildIndex && !failed)) return;
    pendingSubmit.current = null;
    const item = flatResults[selectedIndex];
    if (
      open &&
      !failed &&
      item &&
      pending.user === user &&
      pending.query === query &&
      document.activeElement === inputRef.current
    )
      latest.current.selectItem(item);
  }, [open, failed, buildIndex, flatResults, selectedIndex, query, user]);

  // Keyboard shortcut: Cmd+K / Ctrl+K + custom event from TopBarV2 search trigger
  useEffect(() => {
    const handleKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key === "k") {
        e.preventDefault();
        if (latest.current.open) {
          latest.current.closePalette();
        } else {
          latest.current.openPalette();
        }
      }
    };
    const handleOpen = () => latest.current.openPalette();
    globalThis.addEventListener("keydown", handleKeyDown);
    globalThis.addEventListener("open-command-palette", handleOpen);
    return () => {
      globalThis.removeEventListener("keydown", handleKeyDown);
      globalThis.removeEventListener("open-command-palette", handleOpen);
    };
  }, []);

  if (!isClient) return null;

  if (!open) return null;

  // Keeps the arrow-key selection inside the scrolled list.
  const moveTo = (index: number) => {
    setSelectedIndex(index);
    document
      .getElementById(flatResults[index]?.id ?? "")
      ?.scrollIntoView?.({ block: "nearest" });
  };

  const handleInputKeyDown = (e: ReactKeyboardEvent<HTMLInputElement>) => {
    switch (e.key) {
      case "ArrowDown":
        e.preventDefault();
        pendingSubmit.current = null;
        if (!buildIndex) setSelectedIndex((index) => index + 1);
        else if (flatResults.length)
          moveTo(Math.min(selectedIndex + 1, flatResults.length - 1));
        break;
      case "ArrowUp":
        e.preventDefault();
        pendingSubmit.current = null;
        if (!buildIndex) setSelectedIndex((index) => Math.max(index - 1, 0));
        else moveTo(Math.max(selectedIndex - 1, 0));
        break;
      case "Enter":
        e.preventDefault();
        if (e.nativeEvent.isComposing) return;
        if (!buildIndex && !failed && query.trim()) {
          pendingSubmit.current = { user, query };
        } else if (flatResults[selectedIndex]) {
          selectItem(flatResults[selectedIndex]);
        }
        break;
      case "Escape":
        e.preventDefault();
        closePalette();
        break;
    }
  };

  // Track cumulative index across groups
  let cumulativeIndex = 0;

  return (
    <div
      role="dialog"
      aria-modal="true"
      aria-label="Command palette"
      style={{
        position: "fixed",
        inset: 0,
        zIndex: 9999,
        display: "flex",
        alignItems: "flex-start",
        justifyContent: "center",
        padding: "min(20vh, 120px) 16px 0",
      }}
      className="glass-scrim"
      onClick={(e) => {
        if (e.target === e.currentTarget) closePalette();
      }}
    >
      <div
        className="glass-elevated"
        style={{
          width: "100%",
          maxWidth: "560px",
          borderRadius: "var(--radius-glass, 16px)",
          overflow: "hidden",
        }}
      >
        {/* Search input */}
        <div
          style={{
            display: "flex",
            alignItems: "center",
            gap: "10px",
            padding: "12px 16px",
            borderBottom: "1px solid var(--border-subtle)",
          }}
        >
          <svg
            width="18"
            height="18"
            viewBox="0 0 20 20"
            fill="none"
            stroke="var(--text-muted)"
            strokeWidth="2"
            strokeLinecap="round"
          >
            <circle cx="9" cy="9" r="6" />
            <path d="M13.5 13.5L17 17" />
          </svg>
          <input
            ref={inputRef}
            type="text"
            placeholder="Search commands, resources, pages…"
            value={query}
            role="combobox"
            aria-expanded="true"
            aria-haspopup="listbox"
            aria-controls="cmd-results"
            aria-activedescendant={flatResults[selectedIndex]?.id}
            onBlur={() => {
              pendingSubmit.current = null;
            }}
            onChange={(e) => {
              pendingSubmit.current = null;
              setQuery(e.currentTarget.value);
              setSelectedIndex(0);
            }}
            onKeyDown={handleInputKeyDown}
            style={{
              flex: 1,
              minWidth: 0,
              background: "transparent",
              border: "none",
              outline: "none",
              color: "var(--text-primary)",
              fontSize: "14px",
            }}
          />
          <kbd
            style={{
              fontSize: "11px",
              color: "var(--text-muted)",
              border: "1px solid var(--border-subtle)",
              borderRadius: "4px",
              padding: "2px 6px",
            }}
          >
            esc
          </kbd>
        </div>

        {/* Results */}
        <div
          id="cmd-results"
          role="listbox"
          style={{
            maxHeight: "min(360px, 50vh)",
            overflowY: "auto",
            padding: "8px 0",
          }}
        >
          {flatResults.length === 0 && (
            <div
              style={{
                padding: "24px 16px",
                textAlign: "center",
                color: "var(--text-muted)",
                fontSize: "13px",
              }}
            >
              {failed
                ? "Could not load search. Reload the page to retry."
                : buildIndex
                  ? "No results found"
                  : "Loading commands…"}
            </div>
          )}
          {grouped.map((group) => {
            const groupItems = group.items.map((item) => {
              const index = cumulativeIndex++;
              const isSelected = index === selectedIndex;
              return (
                <button
                  key={item.id}
                  type="button"
                  id={item.id}
                  role="option"
                  aria-selected={index === selectedIndex}
                  onClick={() => selectItem(item)}
                  onMouseMove={(e) => {
                    // The arrow keys scroll rows under a resting pointer,
                    // which is not the user pointing at them.
                    if (e.movementX || e.movementY) setSelectedIndex(index);
                  }}
                  style={{
                    display: "flex",
                    alignItems: "center",
                    gap: "10px",
                    width: "100%",
                    padding: "8px 16px",
                    background: isSelected
                      ? "var(--accent-dim)"
                      : "transparent",
                    border: "none",
                    color: isSelected
                      ? "var(--text-primary)"
                      : "var(--text-secondary)",
                    fontSize: "13px",
                    cursor: "pointer",
                    textAlign: "left",
                    borderRadius: 0,
                  }}
                >
                  <span
                    title={item.label}
                    style={{
                      flex: 1,
                      overflow: "hidden",
                      textOverflow: "ellipsis",
                      whiteSpace: "nowrap",
                    }}
                  >
                    {item.label}
                  </span>
                  {item.detail && (
                    <span
                      title={item.detail}
                      style={{
                        fontSize: "11px",
                        color: "var(--text-muted)",
                        maxWidth: "45%",
                        overflow: "hidden",
                        textOverflow: "ellipsis",
                        whiteSpace: "nowrap",
                      }}
                    >
                      {item.detail}
                    </span>
                  )}
                </button>
              );
            });

            return (
              <div key={group.type}>
                <div
                  style={{
                    padding: "6px 16px 4px",
                    fontSize: "11px",
                    fontWeight: 500,
                    color: "var(--text-muted)",
                  }}
                >
                  {TYPE_LABELS[group.type] ?? group.type}
                </div>
                {groupItems}
              </div>
            );
          })}
        </div>

        {/* Footer with keyboard hints */}
        <div
          style={{
            display: "flex",
            alignItems: "center",
            gap: "16px",
            padding: "8px 16px",
            borderTop: "1px solid var(--border-subtle)",
            fontSize: "11px",
            color: "var(--text-muted)",
          }}
        >
          <span style={{ display: "flex", alignItems: "center", gap: "4px" }}>
            <kbd
              style={{
                border: "1px solid var(--border-subtle)",
                borderRadius: "3px",
                padding: "1px 4px",
                fontSize: "11px",
              }}
            >
              {"\u2191\u2193"}
            </kbd>
            Navigate
          </span>
          <span style={{ display: "flex", alignItems: "center", gap: "4px" }}>
            <kbd
              style={{
                border: "1px solid var(--border-subtle)",
                borderRadius: "3px",
                padding: "1px 4px",
                fontSize: "11px",
              }}
            >
              {"\u21B5"}
            </kbd>
            Select
          </span>
          <span style={{ display: "flex", alignItems: "center", gap: "4px" }}>
            <kbd
              style={{
                border: "1px solid var(--border-subtle)",
                borderRadius: "3px",
                padding: "1px 4px",
                fontSize: "11px",
              }}
            >
              esc
            </kbd>
            Close
          </span>
        </div>
      </div>
    </div>
  );
}
