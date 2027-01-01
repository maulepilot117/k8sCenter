import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  DeferredPanel,
  type PanelLoader,
} from "@/components/ui/DeferredPanel.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import FlowViewer from "@/src/islands/FlowViewer.tsx";
import NetworkOverview from "@/src/islands/NetworkOverview.tsx";
import ResourceTable from "@/src/islands/ResourceTable.tsx";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { selectedNamespace } from "@/src/lib/namespace.ts";
import { useCountSubtitle } from "@/src/lib/resource-counts.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";
import { wizardIntent } from "@/src/lib/wizard-intent.ts";

type WizardComponent = PanelLoader<{ onClose: () => void }> | null;

const WIZARD_MAP: Record<string, WizardComponent> = {
  services: () => import("@/src/islands/ServiceWizard.tsx"),
  ingresses: () => import("@/src/islands/IngressWizard.tsx"),
  networkpolicies: () => import("@/src/islands/NetworkPolicyWizard.tsx"),
};

function resolveTab(currentPath: string): {
  kind: string;
  title: string;
  createLabel?: string;
  isFlows: boolean;
  isCni: boolean;
} {
  const path = currentPath.replace(/\/$/, "");

  if (path === "/networking/services") {
    return {
      kind: "services",
      title: "Services",
      createLabel: "New Service",
      isFlows: false,
      isCni: false,
    };
  }

  if (path === "/networking/flows") {
    return { kind: "", title: "Flows", isFlows: true, isCni: false };
  }

  if (path === "/networking/ingresses") {
    return {
      kind: "ingresses",
      title: "Ingresses",
      createLabel: "New Ingress",
      isFlows: false,
      isCni: false,
    };
  }

  if (path === "/networking/networkpolicies") {
    return {
      kind: "networkpolicies",
      title: "Network Policies",
      createLabel: "New Network Policy",
      isFlows: false,
      isCni: false,
    };
  }

  if (path === "/networking/cilium-policies") {
    return {
      kind: "ciliumnetworkpolicies",
      title: "Cilium Network Policies",
      isFlows: false,
      isCni: false,
    };
  }

  if (path === "/networking/endpointslices") {
    return {
      kind: "endpointslices",
      title: "EndpointSlices",
      isFlows: false,
      isCni: false,
    };
  }

  // Default (landing /networking): show CNI overview
  return {
    kind: "",
    title: "Overview",
    isFlows: false,
    isCni: true,
  };
}

export default function NetworkingDashboard({
  currentPath,
}: {
  currentPath: string;
}) {
  // Re-render on a namespace change, as the subtitle count follows it.
  useSignalValue(selectedNamespace);

  const { kind, title, createLabel, isFlows, isCni } = resolveTab(currentPath);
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

  const pageTitle = isCni ? "Network" : title;

  const counted = useCountSubtitle(kind, title.toLowerCase());
  const subtitle = isCni
    ? "CNI health, pod addresses, BGP peers and node connectivity"
    : isFlows
      ? "Traffic between workloads, as Hubble sees it"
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
      {/* Floating wizard modal — rendered above everything when open */}
      {wizardOpen && WizardComponent && (
        <DeferredPanel
          label="creation wizard"
          load={WizardComponent}
          panelProps={{ onClose: () => setWizardOpen(false) }}
          onDismiss={() => setWizardOpen(false)}
        />
      )}

      <PageHeader title={pageTitle} description={subtitle}>
        {WizardComponent && (
          <Button
            {...wizardIntent(WizardComponent)}
            onClick={() => setWizardOpen(true)}
          >
            {createLabel ?? `New ${title.replace(/s$/, "")}`}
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
        {isFlows ? (
          <FlowViewer />
        ) : isCni ? (
          <NetworkOverview />
        ) : (
          <ResourceTable kind={kind} title={title} hideHeader />
        )}
      </div>
    </div>
  );
}
