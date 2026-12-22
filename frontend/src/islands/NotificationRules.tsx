import { useCallback, useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { ConfirmDialog } from "@/components/ui/ConfirmDialog.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import ResourceTable, { type Column } from "@/components/ui/ResourceTable.tsx";
import { notifApi } from "@/lib/api.ts";
import type {
  NotifChannel,
  NotifRule,
  NotifRuleInput,
  NotifSeverity,
  NotifSource,
} from "@/lib/notif-center-types.ts";
import {
  NOTIF_SEVERITIES,
  NOTIF_SOURCE_CATEGORIES,
  SOURCE_LABELS,
} from "@/lib/notif-center-types.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";

/** Capitalize first letter of a severity for display. */
function capFirst(s: string): string {
  return s.charAt(0).toUpperCase() + s.slice(1);
}

const COLUMNS: Column[] = [
  { key: "name", label: "Name" },
  { key: "sources", label: "Sources" },
  { key: "severities", label: "Severities" },
  { key: "channel", label: "Channel" },
  { key: "enabled", label: "Enabled", width: "72px" },
  { key: "actions", label: "Actions", width: "140px", align: "right" },
];

const INPUT_CLASS =
  "block w-full rounded-md border border-border-primary bg-surface px-3 py-2 text-[13px] text-text-primary";

export default function NotificationRules() {
  const [rules, setRules] = useState<NotifRule[]>([]);
  const [channels, setChannels] = useState<NotifChannel[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  // A failed read is not an empty list.
  const [rulesFailed, setRulesFailed] = useState(false);
  const [channelsFailed, setChannelsFailed] = useState(false);

  // Modal state
  const [showModal, setShowModal] = useState(false);
  const [editingId, setEditingId] = useState<string | null>(null);
  const [formName, setFormName] = useState("");
  const [formSources, setFormSources] = useState<NotifSource[]>([]);
  const [formSeverities, setFormSeverities] = useState<NotifSeverity[]>([]);
  const [formChannelId, setFormChannelId] = useState("");
  const [formEnabled, setFormEnabled] = useState(true);
  const [saving, setSaving] = useState(false);

  // Delete confirmation
  const [deleteTarget, setDeleteTarget] = useState<NotifRule | null>(null);
  const [deleting, setDeleting] = useState(false);

  const fetchRules = useCallback(async () => {
    try {
      const res = await notifApi.listRules();
      setRules(res.data ?? []);
      setRulesFailed(false);
    } catch {
      setRulesFailed(true);
    }
    setLoading(false);
  }, []);

  const fetchChannels = useCallback(async () => {
    try {
      const res = await notifApi.listChannels();
      setChannels(res.data ?? []);
      setChannelsFailed(false);
    } catch {
      setChannelsFailed(true);
    }
  }, []);

  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchRules();
    fetchChannels();
  }, [fetchRules, fetchChannels]);

  const openCreate = () => {
    setEditingId(null);
    setFormName("");
    setFormSources([]);
    setFormSeverities([]);
    setFormChannelId(channels.length > 0 ? channels[0].id : "");
    setFormEnabled(true);
    setError("");
    setShowModal(true);
  };

  const openEdit = (rule: NotifRule) => {
    setEditingId(rule.id);
    setFormName(rule.name);
    setFormSources([...rule.sourceFilter]);
    setFormSeverities([...rule.severityFilter]);
    setFormChannelId(rule.channelId);
    setFormEnabled(rule.enabled);
    setError("");
    setShowModal(true);
  };

  const closeModal = () => {
    setShowModal(false);
    setEditingId(null);
  };

  const handleSave = async () => {
    if (!formName.trim() || !formChannelId) return;
    setSaving(true);
    const input: NotifRuleInput = {
      name: formName.trim(),
      sourceFilter: formSources,
      severityFilter: formSeverities,
      channelId: formChannelId,
      enabled: formEnabled,
    };
    try {
      if (editingId) {
        await notifApi.updateRule(editingId, input);
      } else {
        await notifApi.createRule(input);
      }
      closeModal();
      setLoading(true);
      await fetchRules();
    } catch {
      setError("Failed to save rule");
    }
    setSaving(false);
  };

  // Never rendered: read only by the toggle handler, including after its
  // awaits and by a second press that lands before the next render.
  const togglingIds = useRef<Set<string>>(new Set());

  const handleToggle = async (rule: NotifRule) => {
    if (togglingIds.current.has(rule.id)) return;
    togglingIds.current = new Set([...togglingIds.current, rule.id]);
    try {
      await notifApi.updateRule(rule.id, {
        name: rule.name,
        sourceFilter: rule.sourceFilter,
        severityFilter: rule.severityFilter,
        channelId: rule.channelId,
        enabled: !rule.enabled,
      });
      await fetchRules();
    } catch {
      setError("Failed to toggle rule");
    }
    const next = new Set(togglingIds.current);
    next.delete(rule.id);
    togglingIds.current = next;
  };

  const handleDelete = async (id: string) => {
    setDeleting(true);
    try {
      await notifApi.deleteRule(id);
      setDeleteTarget(null);
      setLoading(true);
      await fetchRules();
    } catch {
      setDeleteTarget(null);
      setError("Failed to delete rule");
    }
    setDeleting(false);
  };

  const toggleSource = (src: NotifSource) => {
    setFormSources((cur) =>
      cur.includes(src) ? cur.filter((s) => s !== src) : [...cur, src],
    );
  };

  const toggleSeverity = (sev: NotifSeverity) => {
    setFormSeverities((cur) =>
      cur.includes(sev) ? cur.filter((s) => s !== sev) : [...cur, sev],
    );
  };

  // --- Render ---

  if (loading) {
    return (
      <p role="status" className="py-12 text-center text-sm text-text-muted">
        Loading rules…
      </p>
    );
  }

  const channelsAlert = (
    <div className="flex flex-col items-start gap-2">
      <div role="alert" className="w-full">
        <Alert variant="error">Channels could not be loaded.</Alert>
      </div>
      <Button variant="secondary" size="sm" onClick={fetchChannels}>
        Retry channels
      </Button>
    </div>
  );

  return (
    <div>
      <PageHeader
        title="Routing rules"
        description="Which notifications are sent to which channel"
      >
        <Button onClick={openCreate}>Create rule</Button>
      </PageHeader>

      {error && !showModal && (
        <div role="alert" className="mb-3">
          <Alert variant="error">{error}</Alert>
        </div>
      )}
      {rulesFailed && (
        <div className="mb-3 flex flex-col items-start gap-2">
          <div role="alert" className="w-full">
            <Alert variant="error">Failed to load rules</Alert>
          </div>
          <Button variant="secondary" size="sm" onClick={fetchRules}>
            Retry
          </Button>
        </div>
      )}
      {channelsFailed && !showModal && (
        <div className="mb-3">{channelsAlert}</div>
      )}

      {rules.length === 0 ? (
        !rulesFailed && (
          <p className="py-8 text-center text-sm text-text-muted">
            No rules configured. Notifications only appear in-app.
          </p>
        )
      ) : (
        <ResourceTable
          columns={COLUMNS}
          chevron={false}
          rows={rules.map((rule) => ({
            id: rule.id,
            cells: {
              name: (
                <span className="font-medium text-text-primary">
                  {rule.name}
                </span>
              ),
              sources: (
                <span className="text-text-secondary">
                  {rule.sourceFilter.length === 0
                    ? "All"
                    : rule.sourceFilter
                        .map((src) => SOURCE_LABELS[src] ?? src)
                        .join(", ")}
                </span>
              ),
              severities: (
                <span className="text-text-secondary">
                  {rule.severityFilter.length === 0
                    ? "All"
                    : rule.severityFilter.map(capFirst).join(", ")}
                </span>
              ),
              channel: (
                <span className="text-text-primary">
                  {rule.channelName ?? rule.channelId}
                </span>
              ),
              enabled: (
                <Button
                  variant="secondary"
                  size="sm"
                  onClick={() => handleToggle(rule)}
                >
                  {rule.enabled ? "On" : "Off"}
                </Button>
              ),
              actions: (
                <div className="flex justify-end gap-1">
                  <Button
                    variant="ghost"
                    size="sm"
                    onClick={() => openEdit(rule)}
                  >
                    Edit
                  </Button>
                  <Button
                    variant="ghost"
                    size="sm"
                    style={{ color: "var(--error)" }}
                    onClick={() => setDeleteTarget(rule)}
                  >
                    Delete
                  </Button>
                </div>
              ),
            },
          }))}
        />
      )}

      {showModal && (
        <div
          className="glass-scrim fixed inset-0 z-50 flex items-center justify-center"
          onClick={(e) => {
            if (e.target === e.currentTarget) closeModal();
          }}
        >
          <div className="glass-elevated max-h-[80vh] w-full max-w-[480px] overflow-y-auto rounded-2xl p-6">
            <h3 className="m-0 mb-4 text-base font-medium text-text-primary">
              {editingId ? "Edit rule" : "Create rule"}
            </h3>
            {error && (
              <div role="alert" className="mb-4">
                <Alert variant="error">{error}</Alert>
              </div>
            )}

            <label className="mb-4 block text-xs font-medium text-text-muted">
              Name
              <input
                type="text"
                value={formName}
                onChange={(e) => setFormName(e.currentTarget.value)}
                placeholder="e.g. Critical alerts to Slack"
                className={`mt-1 ${INPUT_CLASS}`}
              />
            </label>

            <fieldset className="m-0 mb-4 border-0 p-0">
              <legend className="mb-2 text-xs font-medium text-text-muted">
                Source filter (empty = all sources)
              </legend>
              <div className="flex flex-col gap-3">
                {NOTIF_SOURCE_CATEGORIES.map((cat) => (
                  <div key={cat.label}>
                    <div className="mb-1 text-[11px] font-medium text-text-muted">
                      {cat.label}
                    </div>
                    <div className="flex flex-wrap gap-x-4 gap-y-2">
                      {cat.sources.map((src) => (
                        <label
                          key={src}
                          className="flex cursor-pointer items-center gap-1 text-[13px] text-text-primary"
                        >
                          <input
                            type="checkbox"
                            checked={formSources.includes(src)}
                            onChange={() => toggleSource(src)}
                          />
                          {SOURCE_LABELS[src]}
                        </label>
                      ))}
                    </div>
                  </div>
                ))}
              </div>
            </fieldset>

            <fieldset className="m-0 mb-4 border-0 p-0">
              <legend className="mb-2 text-xs font-medium text-text-muted">
                Severity filter (empty = all severities)
              </legend>
              <div className="flex gap-3">
                {NOTIF_SEVERITIES.map((sev) => (
                  <label
                    key={sev}
                    className="flex cursor-pointer items-center gap-1 text-[13px] text-text-primary"
                  >
                    <input
                      type="checkbox"
                      checked={formSeverities.includes(sev)}
                      onChange={() => toggleSeverity(sev)}
                    />
                    {capFirst(sev)}
                  </label>
                ))}
              </div>
            </fieldset>

            <div className="mb-4">
              {channelsFailed ? (
                channelsAlert
              ) : (
                <label className="block text-xs font-medium text-text-muted">
                  Channel
                  <select
                    value={formChannelId}
                    onChange={(e) => setFormChannelId(e.currentTarget.value)}
                    className={`mt-1 ${INPUT_CLASS}`}
                  >
                    {channels.length === 0 ? (
                      <option value="">No channels available</option>
                    ) : (
                      !formChannelId && (
                        <option value="">Select a channel</option>
                      )
                    )}
                    {channels.map((ch) => (
                      <option key={ch.id} value={ch.id}>
                        {ch.name} ({ch.type})
                      </option>
                    ))}
                  </select>
                </label>
              )}
            </div>

            <label className="mb-6 flex cursor-pointer items-center gap-2 text-[13px] text-text-primary">
              <input
                type="checkbox"
                checked={formEnabled}
                onChange={() => setFormEnabled(!formEnabled)}
              />
              Enabled
            </label>

            <div className="flex justify-end gap-2">
              <Button variant="secondary" onClick={closeModal}>
                Cancel
              </Button>
              <Button
                disabled={saving || !formName.trim() || !formChannelId}
                onClick={handleSave}
              >
                {saving ? "Saving…" : editingId ? "Update" : "Create"}
              </Button>
            </div>
          </div>
        </div>
      )}

      {deleteTarget && (
        <ConfirmDialog
          title="Delete rule"
          message={`This permanently deletes the routing rule "${deleteTarget.name}".`}
          confirmLabel="Delete"
          danger
          loading={deleting}
          onConfirm={() => handleDelete(deleteTarget.id)}
          onCancel={() => setDeleteTarget(null)}
        />
      )}
    </div>
  );
}
