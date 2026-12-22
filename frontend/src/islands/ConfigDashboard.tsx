import { type ComponentType, useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ConfigMapWizard from "@/src/islands/ConfigMapWizard.tsx";
import ResourceTable from "@/src/islands/ResourceTable.tsx";
import SecretWizard from "@/src/islands/SecretWizard.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useCountSubtitle } from "@/src/lib/resource-counts.ts";

type WizardComponent = ComponentType<{ onClose: () => void }> | null;

const WIZARD_MAP: Record<string, WizardComponent> = {
  configmaps: ConfigMapWizard,
  secrets: SecretWizard,
};

function resolveTab(currentPath: string): {
  kind: string;
  title: string;
} {
  const path = currentPath.replace(/\/$/, "");

  if (path === "/config/configmaps") {
    return { kind: "configmaps", title: "ConfigMaps" };
  }

  if (path === "/config/secrets") {
    return { kind: "secrets", title: "Secrets" };
  }

  if (path === "/config/serviceaccounts") {
    return { kind: "serviceaccounts", title: "Service Accounts" };
  }

  if (path === "/config/resourcequotas") {
    return { kind: "resourcequotas", title: "Resource Quotas" };
  }

  if (path === "/config/limitranges") {
    return { kind: "limitranges", title: "Limit Ranges" };
  }

  // Default (landing /config): show ConfigMaps
  return { kind: "configmaps", title: "ConfigMaps" };
}

export default function ConfigDashboard({
  currentPath,
}: {
  currentPath: string;
}) {
  const { kind, title } = resolveTab(currentPath);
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
      const url = new URL(globalThis.location.href);
      url.searchParams.delete("action");
      globalThis.history.replaceState({}, "", url.toString());
    }
  }, [WizardComponent]);

  // Subtitle derived from live counts — no invented data. Secrets are never
  // counted (they stay out of the informer cache), so their count is unknown
  // and the subtitle is left out rather than reading "0 secrets".
  const subtitle = useCountSubtitle(kind, title.toLowerCase());

  return (
    <div
      style={{
        display: "flex",
        flexDirection: "column",
        height: "calc(100% + var(--fab-clearance))",
        marginBottom: "calc(-1 * var(--fab-clearance))",
      }}
    >
      {/* Floating wizard modal — rendered above everything when open */}
      {wizardOpen && WizardComponent && (
        <WizardComponent onClose={() => setWizardOpen(false)} />
      )}

      <PageHeader title={title} description={subtitle}>
        {WizardComponent && (
          <Button onClick={() => setWizardOpen(true)}>
            New {title.replace(/s$/, "")}
          </Button>
        )}
      </PageHeader>

      {/* Content area */}
      <div
        style={{
          flex: 1,
          minHeight: 0,
          overflow: "auto",
          paddingBottom: "var(--fab-clearance)",
        }}
      >
        <ResourceTable kind={kind} title={title} hideHeader />
      </div>
    </div>
  );
}
