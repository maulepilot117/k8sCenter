import { useEffect } from "react";
import HelmRepositorySettings from "@/src/islands/HelmRepositorySettings.tsx";
import RubrikSettings from "@/src/islands/RubrikSettings.tsx";
import { useIsClient } from "@/src/lib/use-is-client.ts";

// The Monitoring and Alerting sections that lived here saved app_settings
// values the backend never reads, wrote the masked "****" secrets back over
// the stored ones, and their test-email button sent the wrong method. Email
// alerting is configured at /alerting/settings.
export default function SettingsPage() {
  const isClient = useIsClient();

  // /settings/rubrik redirects to #rubrik. The Rubrik section mounts after
  // the server pass, so scroll to it once it is on the page.
  useEffect(() => {
    if (!isClient || globalThis.location?.hash !== "#rubrik") return;
    document.getElementById("rubrik")?.scrollIntoView();
  }, [isClient]);

  if (!isClient) return null;

  return (
    <div className="flex flex-col gap-4">
      <p className="text-sm text-text-secondary">
        Email alerting is configured under{" "}
        <a href="/alerting/settings" className="font-medium text-accent">
          Alerting settings
        </a>
        .
      </p>
      <RubrikSettings />
      <HelmRepositorySettings />
    </div>
  );
}
