import { useCallback, useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import { Timestamp } from "@/components/ui/Field.tsx";
import StatusBadge from "@/components/ui/glass/StatusBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { notifApi } from "@/lib/api.ts";
import type {
  NotifChannel,
  NotifChannelInput,
  NotifChannelType,
} from "@/lib/notif-center-types.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { showToast } from "@/src/lib/toast-store.ts";

const CHANNEL_TYPES: { value: NotifChannelType; label: string }[] = [
  { value: "slack", label: "Slack" },
  { value: "email", label: "Email" },
  { value: "webhook", label: "Webhook" },
];

const COLUMNS: Column[] = [
  { key: "name", label: "Name" },
  { key: "type", label: "Type", width: "80px" },
  { key: "error", label: "Last error" },
  { key: "config", label: "Config", width: "minmax(0, 1.6fr)" },
  { key: "created", label: "Created" },
  { key: "actions", label: "Actions", width: "200px", align: "right" },
];

/** The API returns secrets as "****" plus their last four characters. */
const MASK = "****";

function configText(v: unknown): string {
  if (Array.isArray(v)) return v.join(", ");
  // Nested values are header maps: show which headers exist.
  if (v && typeof v === "object") return Object.keys(v).join(", ");
  return String(v);
}

export default function NotificationChannels() {
  const [channels, setChannels] = useState<NotifChannel[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  // Modal state
  const [modalOpen, setModalOpen] = useState(false);
  const [editingId, setEditingId] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);

  // Form state
  const [formName, setFormName] = useState("");
  const [formType, setFormType] = useState<NotifChannelType>("slack");
  const [formWebhookUrl, setFormWebhookUrl] = useState("");
  const [formRecipients, setFormRecipients] = useState("");
  const [formSchedule, setFormSchedule] = useState("daily");
  const [formUrl, setFormUrl] = useState("");
  const [formSecret, setFormSecret] = useState("");

  // Delete confirmation
  const [deleteTarget, setDeleteTarget] = useState<NotifChannel | null>(null);

  // Test result: channelId -> { ok, timestamp }
  const [testResults, setTestResults] = useState<
    Record<string, { ok: boolean; ts: number }>
  >({});

  const fetchChannels = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await notifApi.listChannels();
      setChannels(res.data ?? []);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to load channels");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchChannels();
  }, [fetchChannels]);

  function resetForm() {
    setFormName("");
    setFormType("slack");
    setFormWebhookUrl("");
    setFormRecipients("");
    setFormSchedule("daily");
    setFormUrl("");
    setFormSecret("");
    setEditingId(null);
  }

  function openCreate() {
    resetForm();
    setModalOpen(true);
  }

  function openEdit(ch: NotifChannel) {
    setEditingId(ch.id);
    setFormName(ch.name);
    setFormType(ch.type);
    // Pre-fill config (values come masked from API)
    const cfg = ch.config ?? {};
    setFormWebhookUrl((cfg.webhookUrl as string) ?? "");
    setFormRecipients(
      Array.isArray(cfg.recipients)
        ? (cfg.recipients as string[]).join(", ")
        : ((cfg.recipients as string) ?? ""),
    );
    setFormSchedule((cfg.schedule as string) ?? "daily");
    setFormUrl((cfg.url as string) ?? "");
    setFormSecret((cfg.secret as string) ?? "");
    setModalOpen(true);
  }

  function buildInput(): NotifChannelInput {
    const base = { name: formName.trim(), type: formType };
    switch (formType) {
      case "slack":
        return { ...base, config: { webhookUrl: formWebhookUrl.trim() } };
      case "email":
        return {
          ...base,
          config: {
            recipients: formRecipients
              .split(",")
              .map((r) => r.trim())
              .filter(Boolean),
            schedule: formSchedule,
          },
        };
      case "webhook":
        return {
          ...base,
          config: {
            url: formUrl.trim(),
            ...(formSecret.trim() ? { secret: formSecret.trim() } : {}),
          },
        };
    }
  }

  function validateUrl(url: string): boolean {
    try {
      const u = new URL(url);
      return u.protocol === "https:" || u.protocol === "http:";
    } catch {
      return false;
    }
  }

  async function handleSave() {
    if (!formName.trim()) {
      showToast("Name is required", "error");
      return;
    }
    // The server replaces the whole config, so a masked value sent back
    // would be stored as the secret.
    if (formType === "webhook" && formSecret.trim().startsWith(MASK)) {
      showToast(
        "Enter the signing secret again, or clear the field to remove signing",
        "error",
      );
      return;
    }
    // Client-side URL validation for Slack and Webhook channels
    if (formType === "slack") {
      const url = formWebhookUrl;
      if (!url || !validateUrl(url)) {
        showToast("Valid Slack webhook URL is required", "error");
        return;
      }
    }
    if (formType === "webhook") {
      const url = formUrl;
      if (!url || !validateUrl(url)) {
        showToast("Valid webhook URL is required", "error");
        return;
      }
    }
    setSaving(true);
    try {
      const input = buildInput();
      if (editingId) {
        await notifApi.updateChannel(editingId, input);
        showToast("Channel updated", "success");
      } else {
        await notifApi.createChannel(input);
        showToast("Channel created", "success");
      }
      setModalOpen(false);
      resetForm();
      await fetchChannels();
    } catch (err) {
      showToast(err instanceof Error ? err.message : "Save failed", "error");
    } finally {
      setSaving(false);
    }
  }

  const testTimers = useRef<Record<string, number>>({});

  async function handleTest(ch: NotifChannel) {
    // Clear any previous timer for this channel
    if (testTimers.current[ch.id]) {
      clearTimeout(testTimers.current[ch.id]);
    }
    // Updates use the functional form: another channel's test may settle
    // while this one is in flight, and a captured map would drop its result.
    try {
      await notifApi.testChannel(ch.id);
      setTestResults((prev) => ({
        ...prev,
        [ch.id]: { ok: true, ts: Date.now() },
      }));
    } catch {
      setTestResults((prev) => ({
        ...prev,
        [ch.id]: { ok: false, ts: Date.now() },
      }));
    }
    // Clear after 3 seconds
    testTimers.current[ch.id] = setTimeout(() => {
      setTestResults((prev) => {
        const cur = { ...prev };
        delete cur[ch.id];
        return cur;
      });
      delete testTimers.current[ch.id];
    }, 3000) as unknown as number;
  }

  async function handleDelete() {
    const target = deleteTarget;
    if (!target) return;
    setSaving(true);
    try {
      await notifApi.deleteChannel(target.id);
      showToast(`Deleted "${target.name}"`, "success");
      setDeleteTarget(null);
      await fetchChannels();
    } catch (err) {
      showToast(err instanceof Error ? err.message : "Delete failed", "error");
    } finally {
      setSaving(false);
    }
  }

  // --- Render helpers ---

  const inputClass =
    "w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-sm text-text-primary";

  function renderConfigForm() {
    switch (formType) {
      case "slack":
        return (
          <div className="mt-3">
            <label className="block text-xs font-medium text-text-primary mb-1">
              Webhook URL
            </label>
            <input
              type="url"
              className={inputClass}
              placeholder="https://hooks.slack.com/services/..."
              value={formWebhookUrl}
              onChange={(e) => setFormWebhookUrl(e.currentTarget.value)}
            />
          </div>
        );
      case "email":
        return (
          <div className="mt-3 space-y-3">
            <div>
              <label className="block text-xs font-medium text-text-primary mb-1">
                Recipients (comma-separated)
              </label>
              <input
                type="text"
                className={inputClass}
                placeholder="admin@example.com, ops@example.com"
                value={formRecipients}
                onChange={(e) => setFormRecipients(e.currentTarget.value)}
              />
            </div>
            <div>
              <label className="block text-xs font-medium text-text-primary mb-1">
                Schedule
              </label>
              <select
                className={inputClass}
                value={formSchedule}
                onChange={(e) => setFormSchedule(e.currentTarget.value)}
              >
                <option value="daily">Daily digest</option>
                <option value="weekly">Weekly digest</option>
              </select>
            </div>
          </div>
        );
      case "webhook":
        return (
          <div className="mt-3 space-y-3">
            <div>
              <label className="block text-xs font-medium text-text-primary mb-1">
                URL
              </label>
              <input
                type="url"
                className={inputClass}
                placeholder="https://example.com/webhook"
                value={formUrl}
                onChange={(e) => setFormUrl(e.currentTarget.value)}
              />
            </div>
            <div>
              <label className="block text-xs font-medium text-text-primary mb-1">
                Secret (optional)
              </label>
              <input
                type="password"
                className={inputClass}
                placeholder="HMAC signing secret"
                value={formSecret}
                onChange={(e) => setFormSecret(e.currentTarget.value)}
              />
              {editingId && formSecret.startsWith(MASK) && (
                <p className="m-0 mt-1 text-xs text-text-muted">
                  The saved secret is hidden. Enter it again to save this
                  channel, or clear the field to remove signing.
                </p>
              )}
            </div>
          </div>
        );
    }
  }

  const hasHeaders = !!channels.find((c) => c.id === editingId)?.config
    ?.headers;

  function renderTestResult(ch: NotifChannel) {
    const result = testResults[ch.id];
    if (!result) return null;
    return result.ok ? (
      <span role="status" className="text-xs text-text-secondary">
        Sent
      </span>
    ) : (
      <span role="status" className="text-xs text-error">
        Failed
      </span>
    );
  }

  function renderList() {
    if (loading && channels.length === 0) {
      return (
        <p role="status" className="py-12 text-center text-sm text-text-muted">
          Loading channels…
        </p>
      );
    }
    if (error) {
      return (
        <div className="flex flex-col items-start gap-2">
          <div role="alert" className="w-full">
            <Alert variant="error">Could not load channels: {error}</Alert>
          </div>
          <Button variant="secondary" size="sm" onClick={fetchChannels}>
            Retry
          </Button>
        </div>
      );
    }
    if (channels.length === 0) {
      return (
        <p className="py-8 text-center text-sm text-text-muted">
          No channels configured yet. Add one to send notifications to Slack,
          email or a webhook.
        </p>
      );
    }
    return (
      <ResourceTable
        columns={COLUMNS}
        chevron={false}
        rows={channels.map((ch) => {
          const config = Object.entries(ch.config ?? {})
            .map(([k, v]) => `${k}: ${configText(v)}`)
            .join("  ");
          return {
            id: ch.id,
            cells: {
              name: (
                <span className="font-medium text-text-primary">{ch.name}</span>
              ),
              type: (
                <span className="text-text-secondary">
                  {CHANNEL_TYPES.find((t) => t.value === ch.type)?.label ??
                    ch.type}
                </span>
              ),
              error: ch.lastError ? (
                <div className="flex flex-col items-start gap-1">
                  <StatusBadge label="Send failed" tone="crit" />
                  <span
                    className="block max-w-full truncate text-xs text-text-secondary"
                    title={ch.lastError}
                  >
                    {ch.lastError}
                  </span>
                  {ch.lastErrorAt && (
                    <span className="text-xs text-text-muted">
                      <Timestamp iso={ch.lastErrorAt} />
                    </span>
                  )}
                </div>
              ) : (
                <span className="text-text-muted">—</span>
              ),
              config: (
                <span
                  className="block truncate font-mono text-xs text-text-secondary"
                  title={config}
                >
                  {config || "—"}
                </span>
              ),
              created: (
                <span className="text-xs text-text-secondary">
                  <Timestamp iso={ch.createdAt} />
                </span>
              ),
              actions: (
                <div className="flex items-center justify-end gap-1">
                  {renderTestResult(ch)}
                  <Button
                    variant="ghost"
                    size="sm"
                    onClick={() => openEdit(ch)}
                  >
                    Edit
                  </Button>
                  <Button
                    variant="ghost"
                    size="sm"
                    onClick={() => handleTest(ch)}
                  >
                    Test
                  </Button>
                  <Button
                    variant="ghost"
                    size="sm"
                    style={{ color: "var(--error)" }}
                    onClick={() => setDeleteTarget(ch)}
                  >
                    Delete
                  </Button>
                </div>
              ),
            },
          };
        })}
      />
    );
  }

  return (
    <div>
      <PageHeader
        title="Notification channels"
        description="Where routing rules can send notifications"
      >
        <Button onClick={openCreate}>Create channel</Button>
      </PageHeader>

      {renderList()}

      {/* Create/Edit Modal */}
      {modalOpen && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center glass-scrim"
          onClick={(e) => {
            if (e.target === e.currentTarget) {
              setModalOpen(false);
              resetForm();
            }
          }}
        >
          <div className="w-full max-w-[480px] glass-elevated rounded-2xl p-6">
            <h3 className="mb-4 text-base font-medium text-text-primary">
              {editingId ? "Edit channel" : "Create channel"}
            </h3>

            {/* Name */}
            <label className="block text-xs font-medium text-text-primary mb-1">
              Name
            </label>
            <input
              type="text"
              className={inputClass}
              placeholder="my-slack-alerts"
              value={formName}
              onChange={(e) => setFormName(e.currentTarget.value)}
            />

            {/* Type radio */}
            <fieldset className="mt-4">
              <legend className="text-xs font-medium text-text-primary mb-2">
                Type
              </legend>
              <div className="flex gap-4">
                {CHANNEL_TYPES.map((t) => (
                  <label
                    key={t.value}
                    className="flex items-center gap-1.5 text-sm cursor-pointer"
                    style={{ color: "var(--text-primary)" }}
                  >
                    <input
                      type="radio"
                      name="channel-type"
                      value={t.value}
                      checked={formType === t.value}
                      // The server keeps a channel's type on update.
                      disabled={editingId !== null}
                      onChange={() => setFormType(t.value)}
                    />
                    {t.label}
                  </label>
                ))}
              </div>
            </fieldset>

            {/* Type-specific config */}
            {renderConfigForm()}
            {hasHeaders && (
              <p className="m-0 mt-3 text-xs text-warning">
                This channel has custom headers set through the API. Saving here
                removes them.
              </p>
            )}

            {/* Actions */}
            <div className="mt-6 flex justify-end gap-2">
              <Button
                variant="secondary"
                onClick={() => {
                  setModalOpen(false);
                  resetForm();
                }}
              >
                Cancel
              </Button>
              <Button disabled={saving} onClick={handleSave}>
                {saving ? "Saving…" : "Save"}
              </Button>
            </div>
          </div>
        </div>
      )}

      {deleteTarget && (
        <ConfirmDialog
          title="Delete channel"
          message={`This permanently deletes the channel "${deleteTarget.name}" and the routing rules that send to it.`}
          typeToConfirm={deleteTarget.name}
          confirmLabel="Delete"
          danger
          loading={saving}
          onConfirm={handleDelete}
          onCancel={() => setDeleteTarget(null)}
        />
      )}
    </div>
  );
}
