import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import HPAWizard from "@/src/islands/HPAWizard.tsx";
import ResourceTable from "@/src/islands/ResourceTable.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useCountSubtitle } from "@/src/lib/resource-counts.ts";

export default function HPAsDashboard() {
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

  const subtitle = useCountSubtitle("hpas", "horizontal pod autoscalers");

  return (
    <div className="flex flex-col h-full">
      {/* Floating wizard modal */}
      {wizardOpen && <HPAWizard onClose={() => setWizardOpen(false)} />}

      <PageHeader title="Horizontal Pod Autoscalers" description={subtitle}>
        <Button onClick={() => setWizardOpen(true)}>New HPA</Button>
      </PageHeader>

      <div style={{ flex: 1, minHeight: 0, overflow: "auto" }}>
        <ResourceTable
          kind="hpas"
          title="Horizontal Pod Autoscalers"
          createHref="/scaling/hpas/new"
          hideHeader
        />
      </div>
    </div>
  );
}
