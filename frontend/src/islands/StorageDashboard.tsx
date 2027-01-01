import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { DeferredPanel } from "@/components/ui/DeferredPanel.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import ResourceTable from "@/src/islands/ResourceTable.tsx";
import SnapshotList from "@/src/islands/SnapshotList.tsx";
import { formatCount, useCountSubtitle } from "@/src/lib/resource-counts.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { wizardIntent } from "@/src/lib/wizard-intent.ts";

const loadStorageClassWizard = () =>
  import("@/src/islands/StorageClassWizard.tsx");

const loadPVCWizard = () => import("@/src/islands/PVCWizard.tsx");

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

  // The counts store can fill before this island hydrates.
  const isClient = useIsClient();
  const pageTitle = isOverview ? "Storage" : title;
  const counted = useCountSubtitle(kind, title.toLowerCase());
  const subtitle = isOverview
    ? "Persistent volumes, claims and storage classes"
    : isSnapshots
      ? "Point-in-time copies of persistent volumes"
      : counted;

  return (
    <div
      style={{
        display: "flex",
        flexDirection: "column",
        height: "calc(100% + var(--fab-clearance))",
        marginBottom: "calc(-1 * var(--fab-clearance))",
      }}
    >
      <PageHeader title={pageTitle} description={subtitle}>
        <Button
          {...wizardIntent(loadPVCWizard)}
          onClick={() => setPvcWizardOpen(true)}
        >
          New PVC
        </Button>
        <Button
          variant="secondary"
          {...wizardIntent(loadStorageClassWizard)}
          onClick={() => setScWizardOpen(true)}
        >
          New StorageClass
        </Button>
      </PageHeader>
      {pvcWizardOpen && (
        <DeferredPanel
          label="creation wizard"
          load={loadPVCWizard}
          panelProps={{ onClose: () => setPvcWizardOpen(false) }}
          onDismiss={() => setPvcWizardOpen(false)}
        />
      )}
      {scWizardOpen && (
        <DeferredPanel
          label="creation wizard"
          load={loadStorageClassWizard}
          panelProps={{ onClose: () => setScWizardOpen(false) }}
          onDismiss={() => setScWizardOpen(false)}
        />
      )}

      {/* Content area */}
      <div
        style={{
          flex: 1,
          minHeight: 0,
          overflow: "auto",
          paddingBottom: "var(--fab-clearance)",
        }}
      >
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
                value={isClient ? formatCount("pvcs") : null}
                href="/storage/pvcs"
              />
              <CountTile
                label="Persistent volumes"
                value={isClient ? formatCount("pvs") : null}
                href="/cluster/pvs"
              />
              <CountTile
                label="Storage classes"
                value={isClient ? formatCount("storageclasses") : null}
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
