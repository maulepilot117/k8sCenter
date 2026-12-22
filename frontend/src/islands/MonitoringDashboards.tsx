import { useEffect, useState } from "react";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { apiGet } from "@/lib/api.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface GrafanaDashboard {
  uid: string;
  title: string;
  url: string;
  tags: string[];
  type: string;
}

export default function MonitoringDashboards() {
  const [dashboards, setDashboards] = useState<GrafanaDashboard[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const isClient = useIsClient();

  useEffect(() => {
    apiGet<GrafanaDashboard[]>("/v1/monitoring/dashboards")
      .then((res) => {
        setDashboards(res.data ?? []);
      })
      .catch((err) => {
        setError(err.message ?? "Failed to load dashboards");
      })
      .finally(() => {
        setLoading(false);
      });
  }, []);

  if (!isClient) return null;

  if (loading) {
    return (
      <div className="flex items-center justify-center p-12">
        <Spinner className="text-brand" />
      </div>
    );
  }

  if (error) {
    return <ErrorBanner message={error} />;
  }

  if (dashboards.length === 0) {
    return (
      <div className="rounded-lg border border-border-primary bg-surface px-5 py-12 text-center">
        <p className="text-sm font-medium text-text-primary">
          No dashboards to show
        </p>
        <p className="mt-1 text-sm text-text-muted">
          Grafana was not found, could not be searched, or has no dashboard
          tagged kubecenter.{" "}
          <a href="/monitoring" className="text-brand hover:underline">
            Check monitoring status
          </a>
        </p>
      </div>
    );
  }

  return (
    <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-3">
      {dashboards.map((d) => (
        <a
          key={d.uid}
          href={`/api/v1/monitoring/grafana/proxy${d.url}?kiosk=1`}
          target="_blank"
          rel="noopener noreferrer"
          className="block rounded-xl border border-border-primary bg-surface p-4 no-underline transition-colors hover:bg-hover"
        >
          <h2 className="m-0 text-sm font-medium text-text-primary">
            {d.title}
          </h2>
          {d.tags && d.tags.length > 0 && (
            <p className="m-0 mt-2 text-xs text-text-muted">
              {d.tags.join(", ")}
            </p>
          )}
          <p className="m-0 mt-1 font-mono text-[11px] text-text-muted">
            {d.uid}
          </p>
        </a>
      ))}
    </div>
  );
}
