import { type FormEvent, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import type { AISettings } from "@/lib/ai-api.ts";
import {
  type Connection,
  connectionLabel,
  connectionPayload,
  providerNames,
  useEditorRequest,
} from "@/lib/ai-editors.ts";
import { api, apiPost } from "@/lib/api.ts";
import { FORM_CONTROL_CLASS as input } from "@/lib/wizard-constants.ts";
import { showToast } from "@/src/lib/toast-store.ts";
import {
  isLocalProvider,
  LocalProviderGuide,
  localEndpointError,
  localEndpointWarning,
} from "./LocalProviderSetup.tsx";

interface Props {
  settings: Pick<AISettings, "connections" | "gatewayOnly">;
  simple?: boolean;
  reload: () => void;
  admin: boolean;
}
const label = "flex flex-col gap-1.5 text-sm font-medium text-text-secondary";
export function Connections({ settings, reload, admin, simple }: Props) {
  const { run, error, setError, busy } = useEditorRequest();
  const [edit, setEdit] = useState<Connection | null>();
  const [kind, setKind] = useState("litellm");
  const [endpoint, setEndpoint] = useState("");
  const local = admin && isLocalProvider(kind);
  const endpointError = local ? localEndpointError(endpoint) : "";
  const endpointWarning =
    local && !endpointError ? localEndpointWarning(endpoint) : "";
  const [revoke, setRevoke] = useState<Connection>();
  const [tested, setTested] = useState<string>();
  const path = admin ? "/v1/ai/admin/connections" : "/v1/ai/me/connections";
  const rows = settings.connections.filter((c) => c.shared === admin);
  const templates = settings.connections.filter(
    (c) => c.shared && c.allowPersonal,
  );
  const canAdd = admin || templates.length > 0;

  function saveConnection(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    if (endpointError) return;
    const form = new FormData(e.currentTarget);
    // No credential in React state or in any response. Clear even when validation fails.
    const field = e.currentTarget.elements.namedItem("credential");
    if (field instanceof HTMLInputElement) field.value = "";
    let body: ReturnType<typeof connectionPayload>;
    try {
      body = connectionPayload(form, admin, edit?.revision ?? 0, templates);
    } catch {
      setError(
        "Check the endpoint, approved gateway and API key. Enter the key again before saving.",
      );
      return;
    }
    const target = edit ? `${path}/${encodeURIComponent(edit.id)}` : path;
    const payload = JSON.stringify(body);
    void run(
      (signal) =>
        api(target, { method: edit ? "PUT" : "POST", body: payload, signal }),
      () => {
        setEdit(undefined);
        showToast("Connection saved.", "success");
        reload();
      },
    );
  }
  function revokeConnection(c: Connection) {
    void run(
      (signal) =>
        api(`${path}/${encodeURIComponent(c.id)}`, {
          method: "DELETE",
          body: JSON.stringify({ revision: c.revision }),
          signal,
        }),
      () => {
        setRevoke(undefined);
        showToast("Connection revoked.", "success");
        reload();
      },
    );
  }
  function testConnection(c: Connection) {
    setTested(undefined);
    void run(
      (signal) =>
        apiPost<{ ready: boolean }>(
          `${path}/${encodeURIComponent(c.id)}/test`,
          { operationId: crypto.randomUUID(), revision: c.revision },
          signal,
        ),
      (res) => {
        if (res.data.ready) setTested(c.id);
        else setError("This connection is not ready.");
      },
    );
  }
  const feedback = error && (
    <div role="alert">
      <Alert>{error}</Alert>
    </div>
  );
  if (edit !== undefined)
    return (
      <form
        autoComplete="off"
        onSubmit={saveConnection}
        className="flex flex-col gap-4"
      >
        <h2 className="text-base font-semibold text-text-primary">
          {edit
            ? admin
              ? "Replace shared connection"
              : "Rotate personal key"
            : admin
              ? "Add connection"
              : "Add personal key"}
        </h2>
        {edit && (
          <Alert variant="warning">
            {admin
              ? "Replacing this connection invalidates its grants and verified model reports and removes all dependent personal keys. Re-enter a key or explicitly clear it."
              : "Rotating your key invalidates grants for the previous revision."}
          </Alert>
        )}
        <fieldset disabled={busy} className="grid min-w-0 gap-4 md:grid-cols-2">
          {admin ? (
            <>
              <label className={label}>
                Provider
                <select
                  className={input}
                  name="kind"
                  value={kind}
                  onChange={(e) => setKind(e.currentTarget.value)}
                >
                  {Object.entries(providerNames)
                    .filter(
                      ([id]) =>
                        !settings.gatewayOnly ||
                        id === "litellm" ||
                        id === "openrouter",
                    )
                    .map(([id, name]) => (
                      <option key={id} value={id}>
                        {name}
                      </option>
                    ))}
                </select>
              </label>
              <label className={label}>
                Endpoint
                <input
                  className={input}
                  type="url"
                  name="endpoint"
                  required
                  placeholder={
                    kind === "ollama"
                      ? "https://models.example"
                      : "https://gateway.example/v1"
                  }
                  value={endpoint}
                  onChange={(e) => setEndpoint(e.currentTarget.value)}
                  aria-invalid={!!endpointError}
                  aria-describedby={
                    endpointError || endpointWarning
                      ? "local-url-feedback"
                      : undefined
                  }
                />
              </label>
              {(endpointError || endpointWarning) && (
                <p
                  role={endpointError ? "alert" : "status"}
                  className="text-sm text-text-secondary md:col-span-2"
                  id="local-url-feedback"
                >
                  {endpointError || endpointWarning}
                </p>
              )}
              {local && <LocalProviderGuide kind={kind} simple={simple} />}
              <p className="text-xs text-text-muted md:col-span-2">
                Use the approved base URL. Endpoints are visible to users of a
                template. Keep keys, query parameters and fragments out of the
                URL.
              </p>
              <label className={label}>
                Trust reference (optional)
                <input
                  className={input}
                  name="trustRef"
                  defaultValue={edit?.trustRef}
                />
              </label>
            </>
          ) : (
            <label className={label}>
              Gateway
              <select
                className={input}
                name="templateId"
                required
                defaultValue={edit?.templateId ?? ""}
              >
                <option value="">Choose an approved destination</option>
                {templates
                  .filter(
                    (t) =>
                      !edit ||
                      (t.id === edit.templateId &&
                        t.revision === edit.templateRev),
                  )
                  .map((t) => (
                    <option key={t.id} value={t.id}>
                      {connectionLabel(t)} · v{t.revision}
                    </option>
                  ))}
              </select>
            </label>
          )}
          <label className={label}>
            API key
            <input
              type="password"
              autoComplete="new-password"
              spellCheck={false}
              className={input}
              name="credential"
              required={!admin}
              maxLength={16384}
              placeholder={
                admin && !edit ? "Optional for templates" : "Enter a new key"
              }
            />
          </label>
          {admin && (
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                name="allowPersonal"
                defaultChecked={edit?.allowPersonal}
              />
              Allow personal keys
            </label>
          )}
          {admin && edit && (
            <label className="flex items-center gap-2 text-sm">
              <input type="checkbox" name="clearKey" />
              Clear shared key if left blank
            </label>
          )}
        </fieldset>
        {feedback}
        <div className="flex flex-wrap gap-2">
          <Button type="submit" loading={busy} disabled={!!endpointError}>
            Save connection
          </Button>
          <Button
            variant="secondary"
            disabled={busy}
            onClick={() => {
              setError("");
              setEdit(undefined);
            }}
          >
            Cancel
          </Button>
        </div>
      </form>
    );
  return (
    <section className="flex flex-col gap-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className="text-base font-semibold text-text-primary">
            {admin
              ? simple
                ? "Provider connections"
                : "Shared connections"
              : "Personal connections"}
          </h2>
          <p className="mt-1 text-sm text-text-secondary">
            {admin
              ? simple
                ? "Connect a provider or gateway, then choose a model. Only you can use it until you share it."
                : "Register a provider or gateway, then grant access per cluster."
              : "Use your own key with a destination approved by your administrator."}
          </p>
        </div>
        {canAdd && (
          <Button
            disabled={busy || !!revoke}
            onClick={() => {
              setError("");
              setTested(undefined);
              setKind("litellm");
              setEndpoint("");
              setEdit(null);
            }}
          >
            {admin ? "Add connection" : "Add personal key"}
          </Button>
        )}
      </div>
      {feedback}
      {!rows.length && (
        <p className="rounded-lg border border-dashed border-border-primary px-4 py-6 text-center text-sm text-text-secondary">
          {canAdd
            ? "No connections yet."
            : "Personal keys are off for all connections. An administrator can enable Allow personal keys in AI Settings. Shared access works separately."}
        </p>
      )}
      {rows.map((c) => (
        <div
          key={c.id}
          className="flex flex-col gap-3 rounded-lg border border-border-primary p-4"
        >
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="min-w-0">
              <div className="flex flex-wrap items-center gap-2 text-sm">
                <strong>{providerNames[c.kind ?? ""] ?? c.kind}</strong>
                <span className="text-text-secondary">
                  v{c.revision} ·{" "}
                  {c.hasCredential ? "Key configured" : "No key"}
                  {c.allowPersonal ? " · Personal keys allowed" : ""}
                </span>
              </div>
              <p className="mt-1 break-all font-mono text-xs text-text-secondary">
                {c.endpoint}
              </p>
              {!admin && (
                <p className="mt-1 break-all font-mono text-xs text-text-muted">
                  Route ID {c.id}
                </p>
              )}
            </div>
            <div className="flex flex-wrap gap-2">
              {!admin && (
                <Button
                  size="sm"
                  variant="secondary"
                  disabled={busy || !!revoke}
                  onClick={() => testConnection(c)}
                >
                  Test connection
                </Button>
              )}
              <Button
                size="sm"
                variant="secondary"
                disabled={busy || !!revoke}
                onClick={() => {
                  setError("");
                  setTested(undefined);
                  setKind(c.kind ?? "litellm");
                  setEndpoint(c.endpoint ?? "");
                  setEdit(c);
                }}
              >
                {admin ? "Replace" : "Rotate key"}
              </Button>
              <Button
                size="sm"
                variant="ghost"
                disabled={busy || !!revoke}
                onClick={() => {
                  setError("");
                  setTested(undefined);
                  setRevoke(c);
                }}
              >
                Revoke
              </Button>
            </div>
          </div>
          {tested === c.id && (
            <div role="status">
              <Alert variant="success">
                The approved destination and stored credential are ready. This
                check does not contact the provider or verify key acceptance.
              </Alert>
            </div>
          )}
          {revoke === c && (
            <>
              <Alert variant="warning">
                {admin
                  ? "This removes the shared key and all attached personal keys. "
                  : "This removes your key from k8sCenter. "}
                The provider key remains valid until revoked at the provider.
              </Alert>
              <div className="flex gap-2">
                <Button
                  variant="danger"
                  loading={busy}
                  onClick={() => revokeConnection(c)}
                >
                  Confirm revoke
                </Button>
                <Button
                  variant="secondary"
                  disabled={busy}
                  onClick={() => setRevoke(undefined)}
                >
                  Cancel
                </Button>
              </div>
            </>
          )}
        </div>
      ))}
    </section>
  );
}
