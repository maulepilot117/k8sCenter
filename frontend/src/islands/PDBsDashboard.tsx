import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { DeferredPanel } from "@/components/ui/DeferredPanel.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable from "@/src/islands/ResourceTable.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useCountSubtitle } from "@/src/lib/resource-counts.ts";
import { wizardIntent } from "@/src/lib/wizard-intent.ts";

const loadPDBWizard = () => import("@/src/islands/PDBWizard.tsx");

export default function PDBsDashboard() {
  const [wizardOpen, setWizardOpen] = useState(false);

  // Auto-open wizard when navigated with ?action=create (e.g. from CommandPalette)
  useEffect(() => {
    if (!IS_BROWSER) return;
    if (
      new URL(globalThis.location.href).searchParams.get("action") === "create"
    ) {
      setWizardOpen(true);
      const url = new URL(globalThis.location.href);
      url.searchParams.delete("action");
      globalThis.history.replaceState({}, "", url.toString());
    }
  }, []);

  const subtitle = useCountSubtitle(
    "poddisruptionbudgets",
    "pod disruption budgets",
  );

  return (
    <div className="flex flex-col h-full">
      {/* Floating wizard modal */}
      {wizardOpen && (
        <DeferredPanel
          label="creation wizard"
          load={loadPDBWizard}
          panelProps={{ onClose: () => setWizardOpen(false) }}
          onDismiss={() => setWizardOpen(false)}
        />
      )}

      <PageHeader title="Pod Disruption Budgets" description={subtitle}>
        <Button
          {...wizardIntent(loadPDBWizard)}
          onClick={() => setWizardOpen(true)}
        >
          New PDB
        </Button>
      </PageHeader>

      <div style={{ flex: 1, minHeight: 0, overflow: "auto" }}>
        <ResourceTable
          kind="pdbs"
          title="Pod Disruption Budgets"
          createHref="/scaling/pdbs/new"
          hideHeader
        />
      </div>
    </div>
  );
}
