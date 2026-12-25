import { type SubmitEvent, useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { validThread } from "@/lib/ai-api.ts";
import { ApiError } from "@/lib/api.ts";
import { WIZARD_INPUT_CLASS as field } from "@/lib/wizard-constants.ts";
import type { PinnedScope } from "@/src/lib/ai-session.ts";
import {
  type Fields,
  type RemoteTool,
  type ToolList,
  useToolList,
  type Values,
} from "./remote-tools.ts";
import {
  actions,
  caption,
  grid,
  hint,
  sectionTitle,
  ToolConfirmation,
  ToolData,
  ToolPages,
  ToolStatus,
} from "./ToolControls.tsx";

export default function ToolDialog({
  scope,
  close,
}: {
  scope: PinnedScope;
  close: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const [visible, setVisible] = useState(!document.hidden);
  useEffect(() => {
    const node = dialog.current;
    node?.showModal();
    // Do not revive a credential, preview or result after leaving the page.
    const changed = () => setVisible(!document.hidden);
    document.addEventListener("visibilitychange", changed);
    return () => {
      node?.close();
      document.removeEventListener("visibilitychange", changed);
    };
  }, []);
  return (
    <dialog
      ref={dialog}
      aria-labelledby="tools-heading"
      onCancel={(event) => {
        event.preventDefault();
        close();
      }}
      className="m-auto max-h-[90dvh] w-[min(38rem,95vw)] overflow-y-auto rounded-xl border border-border-primary bg-base p-0 text-text-primary shadow-2xl backdrop:bg-black/60"
    >
      <header className="sticky top-0 z-10 flex items-center justify-between gap-3 border-b border-border-subtle bg-surface px-5 py-4">
        <div className="min-w-0">
          <div className="mb-1 truncate text-xs text-text-secondary">
            {scope.clusterId}
          </div>
          <h2
            id="tools-heading"
            className="m-0 text-lg font-semibold tracking-tight"
          >
            Remote tools
          </h2>
        </div>
        <Button
          size="sm"
          variant="secondary"
          aria-label="Close remote tools"
          onClick={close}
        >
          Close
        </Button>
      </header>
      {visible && <ToolPicker scope={scope} />}
    </dialog>
  );
}
function ToolPicker({ scope }: { scope: PinnedScope }) {
  const list = useToolList(scope, false);
  const [selection, setSelection] = useState("");
  const tool = list.rows?.find((t) => t.id === selection) ?? list.rows?.[0];
  // Pin the initial selection too. A new approval can move it down the list.
  useEffect(() => {
    setSelection(tool?.id ?? "");
  }, [tool?.id]);
  return (
    <div className="space-y-4 wrap-anywhere p-4 text-sm sm:p-5">
      <p className={hint}>
        Run an approved read-only tool. Only your chosen values and dedicated
        credential go to the server. Results stay out of chats and model
        requests.
      </p>
      <ToolStatus list={list} />
      {list.rows?.length === 0 && (
        <p role="status">
          {list.offset
            ? "No more tools."
            : "No approved tools are available to your account in this cluster."}
        </p>
      )}
      {tool && (
        <>
          <label className={caption}>
            Tool
            <select
              className={field}
              disabled={list.busy}
              value={tool.id}
              onChange={(event) => setSelection(event.target.value)}
            >
              {list.rows?.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name} · {t.serverName} {t.serverVersion}
                </option>
              ))}
            </select>
          </label>
          <ToolEditor
            key={JSON.stringify([
              tool.id,
              tool.digest,
              tool.endpoint,
              tool.credentialVersion,
              tool.credentialRevision,
            ])}
            tool={tool}
            list={list}
          />
        </>
      )}
      <ToolPages list={list} />
    </div>
  );
}
interface Preview {
  endpoint: string;
  name: string;
  nonce: string;
  digest: string;
  arguments: Values;
  expiresAt: string;
}
interface Evidence {
  toolId: string;
  digest: string;
  result: Values;
}

function matches(fields: Fields, values: Values) {
  return (
    values &&
    typeof values === "object" &&
    !Array.isArray(values) &&
    Object.keys(fields).length === Object.keys(values).length &&
    Object.entries(fields).every(
      ([name, field]) =>
        Object.hasOwn(values, name) &&
        (field.type === "integer"
          ? Number.isSafeInteger(values[name])
          : field.type === "boolean" && typeof values[name] === "boolean"),
    )
  );
}
function ToolEditor({ tool, list }: { tool: RemoteTool; list: ToolList }) {
  const { run, busy, offset } = list;
  const [preview, setPreview] = useState<Preview>();
  const [evidence, setEvidence] = useState<Values>();
  const [revoking, setRevoking] = useState(false);
  const [error, setError] = useState("");
  const token = useRef<HTMLInputElement>(null);
  const focus = useRef<HTMLHeadingElement>(null);
  const configured = !!tool.credentialVersion;
  const path = `/${tool.id}`;
  const fields = tool.definition.inputSchema.properties;
  function clear() {
    setPreview(undefined);
    setEvidence(undefined);
    setError("");
  }
  useEffect(() => {
    if (preview || evidence) focus.current?.focus();
    if (!preview) return;
    const timer = window.setTimeout(() => {
      setPreview(undefined);
      setError("Preview expired. Preview the request again.");
    }, Date.parse(preview.expiresAt) - Date.now());
    return () => window.clearTimeout(timer);
  }, [preview, evidence]);

  function credential(value?: string) {
    clear();
    setRevoking(false);
    if (token.current) token.current.value = "";
    void run(
      async (request) => {
        if (value === undefined) await request(`${path}/credential`, "DELETE");
        else
          await request(`${path}/credential`, "POST", {
            endpoint: tool.endpoint,
            token: value,
            credentialVersion:
              tool.credentialRevision ?? tool.credentialVersion ?? 0,
          });
      },
      { refresh: offset },
    );
  }
  function prepare(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = event.currentTarget;
    clear();
    if (token.current?.value) {
      setError("Replace the credential or clear the token before previewing.");
      return;
    }
    const args = Object.fromEntries(
      Object.entries(fields).map(([name, field]) => {
        const value = (
          form.elements.namedItem(`arg:${name}`) as HTMLInputElement
        ).value;
        return [
          name,
          field.type === "boolean" ? value === "true" : Number(value),
        ];
      }),
    );
    if (!matches(fields, args)) {
      setError(
        "Enter whole numbers between −9007199254740991 and 9007199254740991.",
      );
      return;
    }
    void run(async (request) => {
      const data = await request<Preview>(`${path}/preview`, "POST", {
        arguments: args,
      });
      if (
        data.endpoint !== tool.endpoint ||
        data.name !== tool.name ||
        !validThread(data.nonce) ||
        !/^[a-f0-9]{64}$/.test(data.digest) ||
        !(Date.parse(data.expiresAt) > Date.now()) ||
        !matches(fields, data.arguments) ||
        Object.keys(args).some((key) => args[key] !== data.arguments[key])
      )
        throw new ApiError(409, 409);
      setPreview(data);
    });
  }
  function invoke(reviewed: Preview) {
    clear();
    if (Date.parse(reviewed.expiresAt) <= Date.now()) {
      setError("Preview expired. Preview the request again.");
      return;
    }
    void run(async (request) => {
      const data = await request<Evidence>(`${path}/invoke`, "POST", {
        nonce: reviewed.nonce,
        digest: reviewed.digest,
        arguments: reviewed.arguments,
        consent: true,
      });
      if (
        data.toolId !== tool.id ||
        data.digest !== tool.digest ||
        !matches(tool.definition.outputSchema.properties, data.result)
      )
        throw new ApiError(502, 502);
      setEvidence(data.result);
    });
  }
  return (
    <fieldset disabled={busy} className="min-w-0 space-y-4">
      <div className="space-y-1">
        <p className={hint}>Destination · MCP {tool.protocol}</p>
        <code>{tool.endpoint}</code>
        <details className="pt-1">
          <summary className="cursor-pointer text-sm text-accent">
            Approved definition
          </summary>
          <p className="text-xs text-text-secondary">SHA-256 · {tool.digest}</p>
          <ToolData data={tool.definition} />
        </details>
      </div>
      <div className="space-y-2 rounded-lg border border-border-subtle bg-surface p-3">
        <h3 className={sectionTitle}>Your credential</h3>
        <p className={hint}>
          {configured ? "Credential saved. " : ""}Use an opaque token issued
          only for this destination. Never paste a k8sCenter or Kubernetes
          token.
        </p>
        <form
          className="space-y-3"
          autoComplete="off"
          onSubmit={(event) => {
            event.preventDefault();
            if (!revoking && token.current?.value)
              credential(token.current.value);
          }}
        >
          <label className={caption}>
            Dedicated bearer token
            <input
              ref={token}
              disabled={revoking}
              required
              type="password"
              minLength={16}
              maxLength={2048}
              autoComplete="new-password"
              className={field}
              onChange={clear}
            />
          </label>
          <div className={actions}>
            {revoking ? (
              <ToolConfirmation
                message="Revoke this credential and invalidate pending previews?"
                confirm="Confirm revocation"
                accept={() => credential()}
                cancel={() => setRevoking(false)}
              />
            ) : (
              <>
                <Button
                  type="submit"
                  size="sm"
                  variant={configured ? "secondary" : "primary"}
                >
                  {configured ? "Replace credential" : "Save credential"}
                </Button>
                {configured && (
                  <Button
                    variant="ghost"
                    size="sm"
                    onClick={() => {
                      clear();
                      if (token.current) token.current.value = "";
                      setRevoking(true);
                    }}
                  >
                    Revoke credential
                  </Button>
                )}
              </>
            )}
          </div>
        </form>
      </div>
      {error && (
        <p role="alert" className="text-warning">
          {error}
        </p>
      )}
      {configured &&
        !revoking &&
        (preview ? (
          <section className="space-y-3 rounded-lg border border-accent bg-surface p-4">
            <h3 ref={focus} tabIndex={-1} className={sectionTitle}>
              Review request
            </h3>
            <p className={hint}>
              Send these values to <strong>{preview.name}</strong> at{" "}
              <code>{preview.endpoint}</code> with your saved credential?
            </p>
            <ToolData data={preview.arguments} />
            <p className={hint}>
              Expires at {new Date(preview.expiresAt).toLocaleTimeString()}.
            </p>
            <div className={actions}>
              <Button onClick={() => invoke(preview)}>Send once</Button>
              <Button variant="secondary" onClick={clear}>
                Cancel
              </Button>
            </div>
          </section>
        ) : (
          <form
            className="space-y-3"
            autoComplete="off"
            onSubmit={prepare}
            onChange={clear}
          >
            <h3 className={sectionTitle}>Request values</h3>
            {Object.keys(fields).length === 0 ? (
              <p className={hint}>This tool takes no arguments.</p>
            ) : (
              <div className={grid}>
                {Object.entries(fields).map(([name, property]) => (
                  <label key={name} className={caption}>
                    {name}
                    {property.type === "boolean" ? (
                      <select
                        name={`arg:${name}`}
                        required
                        className={field}
                        defaultValue=""
                      >
                        <option value="" disabled>
                          Choose a value
                        </option>
                        <option value="true">True</option>
                        <option value="false">False</option>
                      </select>
                    ) : (
                      <input
                        type="text"
                        inputMode="numeric"
                        pattern="-?[0-9]+"
                        placeholder="Integer"
                        name={`arg:${name}`}
                        required
                        className={field}
                      />
                    )}
                  </label>
                ))}
              </div>
            )}
            <Button type="submit" variant="secondary" disabled={busy}>
              Preview request
            </Button>
          </form>
        ))}
      {evidence && (
        <section className="space-y-2">
          <h3 ref={focus} tabIndex={-1} className={sectionTitle}>
            Tool result
          </h3>
          <ToolData data={evidence} />
        </section>
      )}
    </fieldset>
  );
}
