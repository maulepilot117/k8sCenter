import { useEffect, useState } from "react";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import PVCWizard from "@/src/islands/PVCWizard.tsx";
import ResourceTable from "@/src/islands/ResourceTable.tsx";
import SnapshotList from "@/src/islands/SnapshotList.tsx";
import StorageClassWizard from "@/src/islands/StorageClassWizard.tsx";
import {
  countSubtitle,
  formatCount,
  resourceCounts,
} from "@/src/lib/resource-counts.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

function resolveTab(currentPath: string): {
  kind: string;
  title: string;
  createHref?: string;
  clusterScoped?: boolean;
  isOverview: boolean;
  isSnapshots: boolean;
} {
  const path = currentPath.replace(/\/$/, "");

  if (path === "/storage" || path === "/storage/overview") {
    return {
      kind: "",
      title: "Overview",
      isOverview: true,
      isSnapshots: false,
    };
  }

  if (path === "/storage/snapshots") {
    return {
      kind: "",
      title: "Snapshots",
      isOverview: false,
      isSnapshots: true,
    };
  }

  if (path === "/storage/pvcs") {
    return {
      kind: "pvcs",
      title: "Persistent Volume Claims",
      createHref: "/storage/pvcs/new",
      isOverview: false,
      isSnapshots: false,
    };
  }

  if (path === "/cluster/pvs") {
    return {
      kind: "pvs",
      title: "Persistent Volumes",
      clusterScoped: true,
      isOverview: false,
      isSnapshots: false,
    };
  }

  if (path === "/cluster/storageclasses") {
    return {
      kind: "storageclasses",
      title: "Storage Classes",
      clusterScoped: true,
      isOverview: false,
      isSnapshots: false,
    };
  }

  // Default: overview
  return {
    kind: "",
    title: "Overview",
    isOverview: true,
    isSnapshots: false,
  };
}

/** One storage count, linking to its list. An unknown count reads "—". */
function CountTile({
  label,
  value,
  href,
}: {
  label: string;
  value: string | null;
  href: string;
}) {
  return (
    <a
      href={href}
      style={{ flex: "1 1 200px", color: "inherit", textDecoration: "none" }}
    >
      <WidgetShell padding={16}>
        <div style={{ fontSize: "13px", color: "var(--text-muted)" }}>
          {label}
        </div>
        <div
          style={{
            marginTop: "4px",
            fontSize: "24px",
            fontWeight: 500,
            lineHeight: "32px",
            fontFamily: "var(--font-mono)",
            fontVariantNumeric: "tabular-nums",
            color: "var(--text-primary)",
          }}
        >
          {value ?? "—"}
        </div>
      </WidgetShell>
    </a>
  );
}

export default function StorageDashboard({
  currentPath,
}: {
  currentPath: string;
}) {
  const [pvcWizardOpen, setPvcWizardOpen] = useState(false);
  const [scWizardOpen, setScWizardOpen] = useState(false);

  // Auto-open wizard when navigated with ?action=create (e.g. from CommandPalette)
  // biome-ignore lint/correctness/useExhaustiveDependencies: reads the URL once on mount; `currentPath` is fixed for the page
  useEffect(() => {
    const params = new URLSearchParams(globalThis.location?.search ?? "");
    if (params.get("action") === "create") {
      if (currentPath.includes("storageclasses")) {
        setScWizardOpen(true);
      } else {
        setPvcWizardOpen(true);
      }
    }
  }, []);

  const { kind, title, createHref, clusterScoped, isOverview, isSnapshots } =
    resolveTab(currentPath);

  // Re-render when the counts the subtitle and tiles read arrive.
  useSignalValue(resourceCounts);

  const pageTitle = isOverview ? "Storage" : title;
  const subtitle = isOverview
    ? "Persistent volumes, claims and storage classes"
    : isSnapshots
      ? "Point-in-time copies of persistent volumes"
      : countSubtitle(kind, title.toLowerCase());

  return (
    <div style={{ display: "flex", flexDirection: "column", height: "100%" }}>
      {/* Page header */}
      <div
        style={{
          display: "flex",
          alignItems: "flex-start",
          justifyContent: "space-between",
          gap: "16px",
          marginBottom: "20px",
        }}
      >
        <div>
          <h1
            style={{
              margin: 0,
              fontSize: "24px",
              fontWeight: 500,
              letterSpacing: "-0.01em",
              color: "var(--text-primary)",
              lineHeight: 1.2,
            }}
          >
            {pageTitle}
          </h1>
          <p
            style={{
              margin: "4px 0 0",
              fontSize: "13px",
              color: "var(--text-muted)",
            }}
          >
            {subtitle}
          </p>
        </div>
        <div style={{ display: "flex", gap: "8px", flexShrink: 0 }}>
          <button
            type="button"
            onClick={() => setPvcWizardOpen(true)}
            style={{
              display: "inline-flex",
              alignItems: "center",
              gap: "6px",
              padding: "8px 16px",
              fontSize: "13px",
              fontWeight: 500,
              color: "var(--bg-base)",
              background: "var(--accent)",
              borderRadius: "9px",
              border: "none",
              cursor: "pointer",
              whiteSpace: "nowrap",
              fontFamily: "inherit",
            }}
          >
            <svg
              width="14"
              height="14"
              viewBox="0 0 16 16"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.8"
            >
              <path d="M4 8h8M8 4v8" />
            </svg>
            New PVC
          </button>
          <button
            type="button"
            onClick={() => setScWizardOpen(true)}
            style={{
              display: "inline-flex",
              alignItems: "center",
              gap: "6px",
              padding: "8px 16px",
              fontSize: "13px",
              fontWeight: 500,
              color: "var(--text-primary)",
              background: "transparent",
              borderRadius: "9px",
              border: "1px solid var(--border-primary)",
              cursor: "pointer",
              whiteSpace: "nowrap",
              fontFamily: "inherit",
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
              <path d="M4 8h8M8 4v8" />
            </svg>
            New StorageClass
          </button>
        </div>

        {pvcWizardOpen && <PVCWizard onClose={() => setPvcWizardOpen(false)} />}
        {scWizardOpen && (
          <StorageClassWizard onClose={() => setScWizardOpen(false)} />
        )}
      </div>

      {/* Content area */}
      <div style={{ flex: 1, minHeight: 0, overflow: "auto" }}>
        {isOverview ? (
          <div
            style={{
              display: "flex",
              flexDirection: "column",
              gap: "var(--grid-gap, 20px)",
            }}
          >
            <div style={{ display: "flex", flexWrap: "wrap", gap: "12px" }}>
              <CountTile
                label="Persistent volume claims"
                value={formatCount("pvcs")}
                href="/storage/pvcs"
              />
              <CountTile
                label="Persistent volumes"
                value={formatCount("pvs")}
                href="/cluster/pvs"
              />
              <CountTile
                label="Storage classes"
                value={formatCount("storageclasses")}
                href="/cluster/storageclasses"
              />
            </div>

            {/* PVC list — solid surface */}
            <ResourceTable
              kind="pvcs"
              title="Persistent Volume Claims"
              createHref="/storage/pvcs?action=create"
              hideHeader
            />
          </div>
        ) : isSnapshots ? (
          <SnapshotList />
        ) : (
          <ResourceTable
            kind={kind}
            title={title}
            createHref={createHref}
            clusterScoped={clusterScoped}
            hideHeader
          />
        )}
      </div>
    </div>
  );
}
