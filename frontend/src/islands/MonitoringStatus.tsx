import { type ReactNode, useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import { Field, Timestamp } from "@/components/ui/Field.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { apiGet, apiPost } from "@/lib/api.ts";

interface ComponentStatus {
  available: boolean;
  url?: string;
  detectionMethod?: string;
  lastChecked: string;
}

interface DashboardStatus {
  provisioned: boolean;
  count: number;
  error?: string;
}

interface MonitoringStatusData {
  prometheus: ComponentStatus;
  grafana: ComponentStatus;
  dashboards: DashboardStatus;
  hasOperator: boolean;
}

export default function MonitoringStatus() {
  const [status, setStatus] = useState<MonitoringStatusData | null>(null);
  const [loading, setLoading] = useState(true);
  const [rescanning, setRescanning] = useState(false);
  const [error, setError] = useState<string | null>(null);

  function handleRescan() {
    setRescanning(true);
    apiPost<MonitoringStatusData>("/v1/monitoring/rediscover")
      .then((res) => {
        setStatus(res.data);
        setError(null);
      })
      .catch((err) => {
        setError(err.message ?? "Re-scan failed");
      })
      .finally(() => {
        setRescanning(false);
      });
  }

  useEffect(() => {
    setLoading(true);
    apiGet<MonitoringStatusData>("/v1/monitoring/status")
      .then((res) => {
        setStatus(res.data);
        setError(null);
      })
      .catch((err) => {
        setError(err.message ?? "Failed to fetch monitoring status");
      })
      .finally(() => {
        setLoading(false);
      });
  }, []);

  return (
    <div>
      <PageHeader
        title="Monitoring"
        description="The Prometheus and Grafana that k8sCenter found on this cluster"
      >
        {status && (
          <Button
            variant="secondary"
            onClick={handleRescan}
            disabled={rescanning}
          >
            {rescanning ? "Scanning…" : "Re-scan cluster"}
          </Button>
        )}
      </PageHeader>
      {error && <ErrorBanner message={error} />}
      {loading && (
        <div className="flex items-center justify-center p-12">
          <Spinner className="text-brand" />
        </div>
      )}
      {status && (
        <div className="mt-4 grid grid-cols-1 gap-4 md:grid-cols-2">
          <ServiceCard title="Prometheus" service={status.prometheus}>
            <Field
              label="Prometheus Operator"
              value={
                status.hasOperator
                  ? "Detected (ServiceMonitor CRD found)"
                  : "Not detected"
              }
            />
          </ServiceCard>
          <ServiceCard title="Grafana" service={status.grafana}>
            <Field label="Dashboards" value={dashboardText(status)} />
          </ServiceCard>
        </div>
      )}
    </div>
  );
}

function dashboardText({ dashboards, grafana }: MonitoringStatusData): string {
  if (dashboards.error) return `Could not be added: ${dashboards.error}`;
  if (dashboards.provisioned) return `${dashboards.count} added by k8sCenter`;
  return grafana.available
    ? "API provisioning off. Bundled dashboards are available in k8sCenter."
    : "None added by k8sCenter";
}

const DETECTION: Record<string, string> = {
  "config-override": "k8sCenter configuration",
  "service-name": "Service name",
  "service-label": "Service label",
};

/**
 * Discovery finds a Service or a configured URL and never calls it, so this
 * says "found", not "running".
 */
function ServiceCard({
  title,
  service,
  children,
}: {
  title: string;
  service: ComponentStatus;
  children: ReactNode;
}) {
  return (
    <WidgetShell
      title={title}
      action={
        <StatusBadge
          label={service.available ? "Found" : "Not found"}
          tone={service.available ? "ok" : "warn"}
        />
      }
    >
      <dl className="m-0 space-y-3">
        {service.url && <Field label="URL" value={service.url} mono />}
        {service.detectionMethod && (
          <Field
            label="Found by"
            value={
              DETECTION[service.detectionMethod] ?? service.detectionMethod
            }
          />
        )}
        {children}
        {service.lastChecked && (
          <Field
            label="Last checked"
            value={<Timestamp iso={service.lastChecked} />}
          />
        )}
      </dl>
    </WidgetShell>
  );
}
