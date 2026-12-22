import { useEffect, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ErrorBanner } from "@/components/ui/ErrorBanner.tsx";
import { Input } from "@/components/ui/Input.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { apiGet, apiPost, apiPut } from "@/lib/api.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";

interface AlertingSettings {
  enabled: boolean;
  webhookToken: string;
  retentionDays: number;
  rateLimit: number;
  smtp: {
    host: string;
    port: number;
    username: string;
    password: string;
    from: string;
    tlsInsecure: boolean;
  };
}

export default function AlertSettings() {
  const [settings, setSettings] = useState<AlertingSettings | null>(null);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [testing, setTesting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [success, setSuccess] = useState<string | null>(null);

  // Form state
  const [smtpHost, setSmtpHost] = useState("");
  const [smtpPort, setSmtpPort] = useState(587);
  const [smtpUsername, setSmtpUsername] = useState("");
  const [smtpPassword, setSmtpPassword] = useState("");
  const [smtpFrom, setSmtpFrom] = useState("");
  const [smtpTLSInsecure, setSmtpTLSInsecure] = useState(false);
  const [enabled, setEnabled] = useState(false);
  const [rateLimit, setRateLimit] = useState(120);
  const [retentionDays, setRetentionDays] = useState(30);

  function fetchSettings() {
    setLoading(true);
    apiGet<AlertingSettings>("/v1/alerts/settings")
      .then((res) => {
        const s = res.data;
        if (s) {
          setSettings(s);
          setSmtpHost(s.smtp.host);
          setSmtpPort(s.smtp.port);
          setSmtpUsername(s.smtp.username);
          setSmtpFrom(s.smtp.from);
          setSmtpTLSInsecure(s.smtp.tlsInsecure);
          setEnabled(s.enabled);
          setRateLimit(s.rateLimit);
          setRetentionDays(s.retentionDays);
        }
        setError(null);
      })
      .catch((err) => {
        setError(err.message ?? "Failed to fetch settings");
      })
      .finally(() => {
        setLoading(false);
      });
  }

  // biome-ignore lint/correctness/useExhaustiveDependencies: loads once on mount; `fetchSettings` is recreated every render
  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchSettings();
  }, []);

  function handleSave() {
    setSaving(true);
    setError(null);
    setSuccess(null);

    apiPut("/v1/alerts/settings", {
      enabled,
      rateLimit,
      retentionDays,
      smtp: {
        host: smtpHost,
        port: smtpPort,
        username: smtpUsername,
        password: smtpPassword,
        from: smtpFrom,
        tlsInsecure: smtpTLSInsecure,
      },
    })
      .then(() => {
        setSuccess("Settings saved");
        setSmtpPassword("");
        fetchSettings();
      })
      .catch((err) => {
        setError(err.message ?? "Failed to save settings");
      })
      .finally(() => {
        setSaving(false);
      });
  }

  function handleTestEmail() {
    setTesting(true);
    setError(null);
    setSuccess(null);

    apiPost("/v1/alerts/test")
      .then(() => {
        setSuccess("Test email queued");
      })
      .catch((err) => {
        setError(err.message ?? "Failed to send test email");
      })
      .finally(() => {
        setTesting(false);
      });
  }

  if (loading) {
    return (
      <p className="py-12 text-center text-sm text-text-muted">Loading…</p>
    );
  }

  // Without the stored settings the form would hold defaults, and saving them
  // would erase the real SMTP configuration.
  if (!settings) {
    return <ErrorBanner message={error ?? "Failed to fetch settings"} />;
  }

  return (
    <div className="flex flex-col gap-4">
      <Alert variant="warning">
        Changes here last until the backend restarts. Set the
        KUBECENTER_ALERTING_* environment variables to keep them.
      </Alert>

      {error && <ErrorBanner message={error} />}
      {success && <Alert variant="success">{success}</Alert>}

      <WidgetShell title="General">
        <div className="flex flex-col gap-4">
          <Checkbox
            id="alerting-enabled"
            label="Enable alerting (webhook receiver and email notifications)"
            checked={enabled}
            onChange={setEnabled}
          />
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Input
              label="Rate limit (emails/hour)"
              type="number"
              value={String(rateLimit)}
              onChange={(e) =>
                setRateLimit(parseInt(e.currentTarget.value, 10) || 120)
              }
            />
            <Input
              label="Retention (days)"
              type="number"
              value={String(retentionDays)}
              onChange={(e) =>
                setRetentionDays(parseInt(e.currentTarget.value, 10) || 30)
              }
            />
          </div>
          <p className="m-0 text-xs text-text-muted">
            The backend reads the rate limit and retention only when it starts,
            so a change to either here has no effect yet.
          </p>
        </div>
      </WidgetShell>

      <WidgetShell title="Email (SMTP)">
        <div className="flex flex-col gap-4">
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Input
              label="SMTP host"
              value={smtpHost}
              onChange={(e) => setSmtpHost(e.currentTarget.value)}
              placeholder="smtp.example.com"
            />
            <Input
              label="Port"
              type="number"
              value={String(smtpPort)}
              onChange={(e) =>
                setSmtpPort(parseInt(e.currentTarget.value, 10) || 587)
              }
            />
            <Input
              label="Username"
              value={smtpUsername}
              onChange={(e) => setSmtpUsername(e.currentTarget.value)}
            />
            <Input
              label="Password"
              type="password"
              value={smtpPassword}
              onChange={(e) => setSmtpPassword(e.currentTarget.value)}
              placeholder={
                settings.smtp.password
                  ? "Leave empty to keep the current one"
                  : ""
              }
            />
          </div>
          <Input
            label="From address"
            value={smtpFrom}
            onChange={(e) => setSmtpFrom(e.currentTarget.value)}
            placeholder="alerts@example.com"
          />
          <Checkbox
            id="tls-insecure"
            label="Skip TLS verification (development only)"
            checked={smtpTLSInsecure}
            onChange={setSmtpTLSInsecure}
          />
          <p className="m-0 text-xs text-text-muted">
            Email is sent only if an SMTP host was already set when the backend
            started.
          </p>
          <div className="flex gap-2">
            <Button onClick={handleSave} disabled={saving}>
              {saving ? "Saving…" : "Save settings"}
            </Button>
            <Button
              variant="secondary"
              onClick={handleTestEmail}
              disabled={testing}
            >
              {testing ? "Sending…" : "Send test email"}
            </Button>
          </div>
        </div>
      </WidgetShell>

      <WidgetShell title="Alertmanager webhook">
        <div className="flex flex-col gap-3">
          <p className="m-0 text-[13px] text-text-muted">
            Add this receiver to Alertmanager's configuration so that it sends
            alerts to k8sCenter:
          </p>
          <pre className="m-0 overflow-x-auto rounded-lg bg-surface px-4 py-3 font-mono text-xs text-text-primary">
            {WEBHOOK_RECEIVER}
          </pre>
          <p className="m-0 text-[13px] text-text-muted">
            Webhook token:{" "}
            {settings.webhookToken ? (
              <code className="font-mono text-text-primary">
                {settings.webhookToken}
              </code>
            ) : (
              <>
                not set, so every webhook request is refused. Set
                KUBECENTER_ALERTING_WEBHOOKTOKEN and restart the backend.
              </>
            )}
          </p>
        </div>
      </WidgetShell>
    </div>
  );
}

const WEBHOOK_RECEIVER = `receivers:
  - name: kubecenter
    webhook_configs:
      - send_resolved: true
        url: http://<kubecenter-backend>:8080/api/v1/alerts/webhook
        http_config:
          authorization:
            type: Bearer
            credentials: <webhook-token>`;

function Checkbox({
  id,
  label,
  checked,
  onChange,
}: {
  id: string;
  label: string;
  checked: boolean;
  onChange: (checked: boolean) => void;
}) {
  return (
    <div className="flex items-center gap-2">
      <input
        type="checkbox"
        id={id}
        checked={checked}
        onChange={(e) => onChange(e.currentTarget.checked)}
        className="size-4 cursor-pointer accent-(--accent)"
      />
      <label
        htmlFor={id}
        className="cursor-pointer text-[13px] text-text-secondary"
      >
        {label}
      </label>
    </div>
  );
}
