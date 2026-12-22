import { useState } from "react";
import PageHeader from "@/components/ui/PageHeader.tsx";
import NamespaceTopology from "@/src/islands/NamespaceTopology.tsx";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface ESOChainPageProps {
  /** The page's `?namespace=` parameter, read by the server. */
  initialNamespace?: string;
}

export default function ESOChainPage({
  initialNamespace = "",
}: ESOChainPageProps) {
  const [namespace, setNamespace] = useState(initialNamespace);
  const isClient = useIsClient();

  if (!isClient) return null;

  const ns = namespace.trim();

  return (
    <div>
      <PageHeader
        title="ESO chain"
        description="Shows how a SecretStore feeds ExternalSecrets and the Pods that use the resulting Secrets."
      />

      <div className="space-y-4">
        <div className="flex items-center gap-3">
          <label
            className="text-sm font-medium text-text-secondary shrink-0"
            htmlFor="eso-chain-ns"
          >
            Namespace
          </label>
          <input
            id="eso-chain-ns"
            type="text"
            className="w-full max-w-xs rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary focus:outline-none focus:ring-1 focus:ring-brand"
            placeholder="e.g. payments-prod"
            value={namespace}
            aria-describedby="eso-chain-ns-hint"
            onChange={(e) => {
              setNamespace(e.currentTarget.value);
            }}
          />
        </div>
        <p id="eso-chain-ns-hint" className="sr-only">
          Namespace
        </p>

        {ns ? (
          <NamespaceTopology namespace={ns} defaultOverlay="eso-chain" />
        ) : (
          <div className="rounded-lg border border-border-primary bg-surface p-12 text-center">
            <h2 className="m-0 text-sm font-medium text-text-primary">
              Select a namespace
            </h2>
            <p className="m-0 mt-1 text-sm text-text-muted">
              Enter a namespace above to see its chain.
            </p>
          </div>
        )}
      </div>
    </div>
  );
}
