import { type SubmitEvent, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import type { PolicySet } from "@/lib/ai-api.ts";
import { WIZARD_INPUT_CLASS as field } from "@/lib/wizard-constants.ts";
import { type PinnedScope, useAIScope } from "@/src/lib/ai-session.ts";
import {
  protocol,
  type RemoteTool,
  type ToolList,
  useToolList,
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

export function ToolRegistry({ policies }: { policies: PolicySet | null }) {
  const scope = useAIScope();
  if (!scope)
    return (
      <p role="alert">
        Remote tools are unavailable for this session or cluster.
      </p>
    );
  const registration =
    policies &&
    policies.clusterId === scope.clusterId &&
    policies.generation === scope.generation &&
    typeof policies.bindingId === "string" &&
    policies.bindingId.trim()
      ? policies
      : null;
  return (
    <Registry
      key={JSON.stringify([scope.key, registration?.bindingId])}
      scope={scope}
      registration={registration}
    />
  );
}
function Registry({
  scope,
  registration,
}: {
  scope: PinnedScope;
  registration: PolicySet | null;
}) {
  const list = useToolList(scope, true);
  const [review, setReview] = useState(false);
  return (
    <>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 className={sectionTitle}>Remote MCP tools</h2>
          <p className={hint}>
            Review read-only tools for <strong>{scope.clusterId}</strong> using
            MCP {protocol}. To change an approval, disable it and review a new
            definition.
          </p>
        </div>
        {!review && (
          <Button
            size="sm"
            disabled={!registration || !list.rows || list.busy}
            onClick={() => setReview(true)}
          >
            Review new tool
          </Button>
        )}
      </div>
      {!registration && (
        <p role="alert" className="text-warning">
          Refresh AI settings to verify the current cluster registration before
          approving tools.
        </p>
      )}
      {registration && list.rows && review && (
        <ReviewForm
          registration={registration}
          list={list}
          close={() => setReview(false)}
        />
      )}
      <ToolStatus list={list} />
      {list.rows && (
        <>
          <h3 className={sectionTitle}>Approval history</h3>
          {list.rows.length === 0 && (
            <p className={hint}>
              {list.offset
                ? "No older reviews."
                : "No tools reviewed for this cluster."}
            </p>
          )}
          {list.rows.map((tool) => (
            <ReviewRecord key={tool.id + tool.state} tool={tool} list={list} />
          ))}
          <ToolPages list={list} />
        </>
      )}
    </>
  );
}

function ReviewRecord({ tool: t, list }: { tool: RemoteTool; list: ToolList }) {
  const [disable, setDisable] = useState(false);
  return (
    <details className="border-t border-border-subtle pt-3">
      <summary className="cursor-pointer text-sm">
        <span
          className={
            t.state === "active"
              ? "text-success"
              : t.state === "quarantined"
                ? "text-warning"
                : "text-text-secondary"
          }
        >
          {t.state}
        </span>
        {" · "}
        <strong>{t.name}</strong> · {t.serverName} {t.serverVersion}
        <span className="mt-1 block font-mono text-xs text-text-secondary">
          {t.endpoint}
        </span>
      </summary>
      <fieldset
        disabled={list.busy}
        className="mt-3 min-w-0 space-y-3 rounded-lg border border-border-subtle bg-base p-4"
      >
        <p className={hint}>
          Approved by {t.reviewer} on {new Date(t.reviewedAt).toLocaleString()}{" "}
          · MCP {t.protocol}
        </p>
        {t.changedAt && (
          <p className={hint}>
            Status changed by {t.changedBy} on{" "}
            {new Date(t.changedAt).toLocaleString()}
          </p>
        )}
        <div className={grid}>
          <div>
            <strong>Server review</strong>
            <p className={hint}>{t.serverReview}</p>Accounts ·{" "}
            {t.serverActors?.join(", ")}
          </div>
          <div>
            <strong>Tool review</strong>
            <p className={hint}>{t.toolReview}</p>Accounts ·{" "}
            {t.toolActors?.join(", ")}
          </div>
        </div>
        <p className={hint}>
          Definition SHA-256 · <code>{t.digest}</code>
        </p>
        <ToolData data={t.definition} />
        {t.state === "active" &&
          (disable ? (
            <ToolConfirmation
              message={`Disable ${t.name} for all users? Re-enabling requires a new review and credentials.`}
              confirm="Confirm disable"
              cancel={() => setDisable(false)}
              accept={() =>
                void list.run(
                  async (request) => {
                    await request(`/${t.id}/disable`, "POST", {});
                  },
                  { refresh: list.offset },
                )
              }
            />
          ) : (
            <Button variant="danger" size="sm" onClick={() => setDisable(true)}>
              Disable tool
            </Button>
          ))}
      </fieldset>
    </details>
  );
}

const sample = {
  name: "status",
  annotations: { readOnlyHint: true },
  inputSchema: {
    type: "object",
    properties: { minutes: { type: "integer" } },
    required: ["minutes"],
    additionalProperties: false,
  },
  outputSchema: {
    type: "object",
    properties: { healthy: { type: "boolean" } },
    required: ["healthy"],
    additionalProperties: false,
  },
};

function ReviewForm({
  registration,
  list,
  close,
}: {
  registration: PolicySet;
  list: ToolList;
  close: () => void;
}) {
  const [error, setError] = useState("");
  function submit(event: SubmitEvent<HTMLFormElement>) {
    event.preventDefault();
    const form = event.currentTarget;
    const read = (key: string) =>
      (form.elements.namedItem(key) as HTMLInputElement).value.trim();
    const actors = (key: string) =>
      read(key)
        .split(/\r?\n/)
        .map((s) => s.trim())
        .filter(Boolean);
    const serverActors = actors("serverActors"),
      toolActors = actors("toolActors");
    if (!toolActors.some((id) => serverActors.includes(id))) {
      setError("Include at least one account ID in both lists.");
      return;
    }
    const definition = read("definition");
    try {
      if (!definition.startsWith("{") || !JSON.parse(definition))
        throw new Error();
    } catch {
      setError("Paste one JSON object from tools/list.");
      return;
    }
    setError("");
    const review = {
      generation: registration.generation,
      bindingId: registration.bindingId,
      serverActors,
      toolActors,
      serverName: read("serverName"),
      serverVersion: read("serverVersion"),
      endpoint: read("endpoint"),
      serverReview: read("serverReview"),
      toolReview: read("toolReview"),
      protocol,
      readOnly: (form.elements.namedItem("readOnly") as HTMLInputElement)
        .checked,
    };
    // Preserve the original JSON so duplicate keys cannot disappear before
    // the server checks the exact reviewed definition.
    const body = `{${JSON.stringify(review).slice(1, -1)},"definition":${definition}}`;
    void list.run(
      async (request) => {
        await request("", "POST", body);
        close();
      },
      { refresh: 0 },
    );
  }
  return (
    <form onSubmit={submit} autoComplete="off">
      <fieldset
        disabled={list.busy}
        className="min-w-0 space-y-4 rounded-lg border border-border-primary bg-base p-4"
      >
        <div>
          <h3 className={sectionTitle}>Review new tool</h3>
          <p className={hint}>
            Cluster {registration.clusterId} · Generation{" "}
            {registration.generation} · Registration {registration.bindingId}
          </p>
          <p className={hint}>
            Use independently verified server details. Approval makes no network
            request to the server. Keep secrets out of these records.
          </p>
        </div>
        <label className={caption}>
          HTTPS endpoint
          <input
            required
            type="url"
            pattern="https://.+"
            name="endpoint"
            placeholder="https://metrics.example.org/mcp"
            className={field}
          />
        </label>
        <div className={grid}>
          <label className={caption}>
            Server name
            <input required name="serverName" className={field} />
          </label>
          <label className={caption}>
            Server version
            <input required name="serverVersion" className={field} />
          </label>
        </div>
        <p className={hint}>
          Enter one exact account ID per line. Only accounts on both lists can
          use the tool.
        </p>
        <div className={grid}>
          {(["Server", "Tool"] as const).map((label) => (
            <div key={label} className="space-y-3">
              <label className={caption}>
                {label} account IDs
                <textarea
                  name={`${label.toLowerCase()}Actors`}
                  required
                  rows={3}
                  className={field}
                />
              </label>
              <label className={caption}>
                {label} review
                <textarea
                  name={`${label.toLowerCase()}Review`}
                  required
                  rows={2}
                  maxLength={256}
                  placeholder={
                    label === "Server"
                      ? "How did you verify this server and its audience?"
                      : "How did you verify the tool’s effects and access?"
                  }
                  className={field}
                />
              </label>
            </div>
          ))}
        </div>
        <div className="space-y-2">
          <p className={hint}>
            Paste the exact tools/list entry. Use closed input and output
            schemas with required integer or boolean fields only.
          </p>
          <details>
            <summary className="cursor-pointer text-sm text-accent">
              Example definition
            </summary>
            <ToolData data={sample} />
          </details>
          <label className={caption}>
            Tool definition (JSON)
            <textarea
              required
              name="definition"
              spellCheck={false}
              rows={6}
              className={`${field} font-mono`}
            />
          </label>
        </div>
        <label className={actions}>
          <input required type="checkbox" name="readOnly" />I verified this
          server and tool are read-only
        </label>
        {error && (
          <p role="alert" className="text-warning">
            {error}
          </p>
        )}
        <div className={actions}>
          <Button type="submit">Approve tool</Button>
          <Button variant="secondary" onClick={close}>
            Cancel
          </Button>
        </div>
      </fieldset>
    </form>
  );
}
