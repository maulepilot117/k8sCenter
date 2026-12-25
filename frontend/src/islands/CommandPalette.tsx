import {
  type KeyboardEvent as ReactKeyboardEvent,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import { useAuth } from "@/lib/auth.ts";
import {
  DOMAIN_SECTIONS,
  flattenGroups,
  SETTINGS_SECTION,
} from "@/lib/constants.ts";
import type { SearchItem } from "@/lib/fuzzy-search.ts";
import { fuzzySearch } from "@/lib/fuzzy-search.ts";
import { aiSectionForRole } from "@/lib/nav.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

export function buildSearchIndex(
  admin = false,
  aiEnabled = false,
): SearchItem[] {
  const items: SearchItem[] = [];

  // Navigation items from DOMAIN_SECTIONS
  for (const section of DOMAIN_SECTIONS) {
    items.push({
      id: `nav-${section.id}`,
      type: "navigation",
      label: section.label,
      detail: section.href,
      href: section.href,
      icon: section.icon,
    });
    for (const tab of flattenGroups(section)) {
      items.push({
        id: `nav-${section.id}-${tab.label}`,
        type: "navigation",
        label: tab.label,
        detail: `${section.label} > ${tab.label}`,
        href: tab.href,
        icon: section.icon,
      });
    }
  }

  const ai = aiSectionForRole(admin, aiEnabled);
  if (ai) {
    for (const tab of flattenGroups(ai)) {
      items.push({
        id: `nav-ai-${tab.label}`,
        type: "navigation",
        label:
          tab.label === "AI Settings"
            ? tab.label
            : `AI ${tab.label.replace(/^My /, "")}`,
        detail: `AI > ${tab.label}`,
        href: tab.href,
        icon: ai.icon,
      });
    }
  }

  // Settings section
  for (const tab of flattenGroups(SETTINGS_SECTION)) {
    items.push({
      id: `nav-settings-${tab.label}`,
      type: "navigation",
      label: tab.label,
      detail: `Settings > ${tab.label}`,
      href: tab.href,
      icon: "settings",
    });
  }

  // Resource items derived from DOMAIN_SECTIONS groups
  for (const section of DOMAIN_SECTIONS) {
    for (const tab of flattenGroups(section)) {
      if (tab.kind) {
        items.push({
          id: `res-${tab.label}`,
          type: "resource",
          label: tab.label,
          detail: tab.href,
          href: tab.href,
        });
      }
    }
  }
  // Quick actions
  const actions = [
    {
      label: "Create Deployment",
      href: "/workloads/deployments?action=create",
    },
    {
      label: "Create StatefulSet",
      href: "/workloads/statefulsets?action=create",
    },
    {
      label: "Create DaemonSet",
      href: "/workloads/daemonsets?action=create",
    },
    { label: "Create Job", href: "/workloads/jobs?action=create" },
    { label: "Create CronJob", href: "/workloads/cronjobs?action=create" },
    { label: "Create Service", href: "/networking/services?action=create" },
    { label: "Apply YAML", href: "/tools/yaml-apply" },
    { label: "Create ConfigMap", href: "/config/configmaps?action=create" },
    { label: "Create Secret", href: "/config/secrets?action=create" },
    { label: "Create Ingress", href: "/networking/ingresses?action=create" },
    {
      label: "Create NetworkPolicy",
      href: "/networking/networkpolicies?action=create",
    },
    { label: "Create HPA", href: "/scaling/hpas?action=create" },
    { label: "Create PDB", href: "/scaling/pdbs?action=create" },
    { label: "Create Namespace", href: "/cluster/namespaces/new" },
    { label: "Investigate resource", href: "/observability/investigate" },
    { label: "Create RoleBinding", href: "/rbac/rolebindings/new" },
    {
      label: "Create ClusterRoleBinding",
      href: "/rbac/clusterrolebindings/new",
    },
    { label: "Create policy", href: "/security/create-policy" },
    { label: "Create user", href: "/settings/users/new" },
    { label: "View policies", href: "/security/policies" },
    { label: "View violations", href: "/security/violations" },
    { label: "View GitOps applications", href: "/gitops/applications" },
    { label: "View ApplicationSets", href: "/gitops/applicationsets" },
    { label: "View GitOps notifications", href: "/gitops/notifications" },
    { label: "View vulnerabilities", href: "/security/vulnerabilities" },
    { label: "View certificates", href: "/security/certificates" },
    {
      label: "View expiring certificates",
      href: "/security/certificates?status=expiring",
    },
    {
      label: "Create Certificate",
      href: "/security/certificates?action=create",
    },
    {
      label: "Create Issuer",
      href: "/security/certificates/issuers/new",
    },
    {
      label: "Create ClusterIssuer",
      href: "/security/certificates/cluster-issuers/new",
    },
    { label: "Create PVC", href: "/storage/pvcs?action=create" },
    { label: "Create StorageClass", href: "/tools/storageclass-wizard" },
    { label: "Create VolumeSnapshot", href: "/storage/snapshots/new" },
    { label: "Schedule snapshot", href: "/storage/snapshots/schedule" },
    {
      label: "External Secrets dashboard",
      href: "/external-secrets/dashboard",
    },
    {
      label: "View ExternalSecrets",
      href: "/external-secrets/external-secrets",
    },
    {
      label: "Create ExternalSecret",
      href: "/external-secrets/external-secrets?action=create",
    },
    {
      label: "View SecretStores",
      href: "/external-secrets/stores",
    },
    {
      label: "Create SecretStore",
      href: "/external-secrets/stores?action=create",
    },
    {
      label: "View ClusterSecretStores",
      href: "/external-secrets/cluster-stores",
    },
    {
      label: "Create ClusterSecretStore",
      href: "/external-secrets/cluster-stores?action=create",
    },
    {
      label: "View ExternalSecrets chain",
      href: "/external-secrets/chain",
    },
    { label: "View Gateway API", href: "/networking/gateway-api" },
    { label: "View service mesh", href: "/networking/mesh" },
    { label: "View mesh routing", href: "/networking/mesh/routing" },
    { label: "View mTLS posture", href: "/networking/mesh/mtls" },
    { label: "View notifications", href: "/notifications" },
    { label: "Notification channels", href: "/admin/notifications/channels" },
    { label: "Notification rules", href: "/admin/notifications/rules" },
    { label: "View namespace limits", href: "/config/namespace-limits" },
    {
      label: "Create namespace limits",
      href: "/config/namespace-limits/new",
    },
    { label: "Create Backup", href: "/backup/backups?action=create" },
    { label: "Create Restore", href: "/backup/restores?action=create" },
    { label: "Create Schedule", href: "/backup/schedules?action=create" },
  ];
  for (const a of actions) {
    items.push({
      id: `action-${a.label}`,
      type: "action",
      label: a.label,
      detail: a.href,
      href: a.href,
    });
  }

  return items;
}

const TYPE_LABELS: Record<string, string> = {
  action: "Quick actions",
  resource: "Resources",
  navigation: "Navigation",
};

const TYPE_ORDER: string[] = ["action", "resource", "navigation"];

export default function CommandPalette() {
  const isClient = useIsClient();
  const [open, setOpen] = useState(false);
  const [query, setQuery] = useState("");
  const [selectedIndex, setSelectedIndex] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);

  const user = useSignalValue(useAuth().user);
  const admin = isClient && !!user?.roles?.includes("admin");
  const aiEnabled = isClient && user?.aiEnabled === true;
  const searchIndex = useMemo(
    () => buildSearchIndex(admin, aiEnabled),
    [admin, aiEnabled],
  );

  const { grouped, flatResults } = useMemo(() => {
    const results = fuzzySearch(searchIndex, query);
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
  }, [searchIndex, query]);

  function openPalette() {
    setOpen(true);
    setQuery("");
    setSelectedIndex(0);
    // Focus input on next tick
    setTimeout(() => inputRef.current?.focus(), 10);
  }

  function closePalette() {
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
  const latest = useLatest({ open, openPalette, closePalette });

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
        moveTo(Math.min(selectedIndex + 1, flatResults.length - 1));
        break;
      case "ArrowUp":
        e.preventDefault();
        moveTo(Math.max(selectedIndex - 1, 0));
        break;
      case "Enter":
        e.preventDefault();
        if (flatResults[selectedIndex]) {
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
            onChange={(e) => {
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
              No results found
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
