import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  DeferredPanel,
  type PanelLoader,
} from "@/components/ui/DeferredPanel.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { DOMAIN_SECTIONS, flattenGroups } from "@/lib/constants.ts";
import ResourceTable from "@/src/islands/ResourceTable.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useCountSubtitle } from "@/src/lib/resource-counts.ts";

const workloadsSection = DOMAIN_SECTIONS.find((s) => s.id === "workloads")!;

type WizardProps = { onClose: () => void };

/** Map from resource kind to a wizard component. Only kinds that have wizards. */
const WIZARD_MAP: Record<string, PanelLoader<WizardProps> | null> = {
  deployments: () => import("@/src/islands/DeploymentWizard.tsx"),
  statefulsets: () => import("@/src/islands/StatefulSetWizard.tsx"),
  daemonsets: () => import("@/src/islands/DaemonSetWizard.tsx"),
  jobs: () => import("@/src/islands/JobWizard.tsx"),
  cronjobs: () => import("@/src/islands/CronJobWizard.tsx"),
};

function resolveKind(currentPath: string): {
  kind: string;
  title: string;
} {
  const tabs = flattenGroups(workloadsSection);
  for (const tab of tabs) {
    if (
      tab.href === currentPath ||
      (currentPath.startsWith(tab.href) && currentPath[tab.href.length] === "/")
    ) {
      return {
        kind: tab.kind!,
        title: tab.label,
      };
    }
  }
  // Default: Deployments
  return {
    kind: "deployments",
    title: "Deployments",
  };
}

export default function WorkloadsDashboard({
  currentPath,
}: {
  currentPath: string;
}) {
  const { kind, title } = resolveKind(currentPath);
  const WizardComponent = WIZARD_MAP[kind] ?? null;

  const [wizardOpen, setWizardOpen] = useState(false);

  // Auto-open wizard when navigated with ?action=create (e.g. from CommandPalette)
  useEffect(() => {
    if (!IS_BROWSER) return;
    if (
      new URL(globalThis.location.href).searchParams.get("action") ===
        "create" &&
      WizardComponent
    ) {
      setWizardOpen(true);
      // Clean the query param so back-navigation doesn't re-open
      const url = new URL(globalThis.location.href);
      url.searchParams.delete("action");
      globalThis.history.replaceState({}, "", url.toString());
    }
  }, [WizardComponent]);

  // Derive subtitle from live counts in the shared store.

  // Build subtitle: "N deployments" — omit degraded clause until we have
  // real degraded data (not invented). The resource table itself shows status.
  const subtitle = useCountSubtitle(kind, title.toLowerCase());

  return (
    <div className="flex flex-col h-full">
      {/* Floating wizard modal — rendered above everything when open */}
      {wizardOpen && WizardComponent && (
        <DeferredPanel
          label="creation wizard"
          load={WizardComponent}
          panelProps={{ onClose: () => setWizardOpen(false) }}
          onDismiss={() => setWizardOpen(false)}
        />
      )}

      <PageHeader title={title} description={subtitle}>
        {WizardComponent && (
          <Button onClick={() => setWizardOpen(true)}>
            New {title.replace(/s$/, "")}
          </Button>
        )}
      </PageHeader>

      {/* Resource table — solid surface, no backdrop-filter */}
      <div style={{ flex: 1, minHeight: 0, overflow: "auto" }}>
        <ResourceTable kind={kind} title={title} hideHeader />
      </div>
    </div>
  );
}
