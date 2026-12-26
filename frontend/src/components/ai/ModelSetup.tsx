import { useEffect, useRef, useState } from "react";
import { Alert } from "@/components/ui/Alert.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { settingsError } from "@/lib/ai-api.ts";
import { ApiError, apiPost } from "@/lib/api.ts";
import { uuidv4 } from "@/lib/uuid.ts";
import { FORM_CONTROL_CLASS as input } from "@/lib/wizard-constants.ts";
import {
  isLocalProvider,
  LocalModelGuide,
  modelIdError,
} from "./LocalProviderSetup.tsx";
import type { Choice, Setup } from "./setup.ts";

interface Catalog {
  models: { model: string; contextLimit?: number }[];
  manual: boolean;
  partial: boolean;
}
interface Preview {
  confirmation: string;
  destination: string;
  prompt: string;
  inputTokens: number;
  outputTokens: number;
  bytes: number;
  expiresAt: string;
  operationId: string;
}
function explain(e: unknown) {
  if (e instanceof ApiError) {
    switch (e.reason) {
      case "catalog_unavailable":
        return "Could not fetch the catalog. Check the connection or enter an approved model ID.";
      case "verification_unavailable":
        return "This provider needs a trusted model report. Ask your installation operator to import it.";
      case "probe_uncertain":
        return "The test may have been billed. Check usage and the audit history before trying again.";
      case "consent_required":
        return "Review the test again. The confirmation expired or was already used.";
      case "export_denied":
        return "Verification needs an eligible administrator. Check your grant or ask an operator to import a trusted model report.";
      case "budget_exceeded":
        return "The test needs a budget with room for one request. Check overlapping limits and pricing.";
    }
  }
  return settingsError(e);
}
export function ModelSetup({
  setup: a,
  pick,
  go,
  refresh,
}: {
  setup: Setup;
  pick: (c: Choice) => void;
  go: (tab: string) => void;
  refresh: (usageKnown: boolean) => void;
}) {
  const { route, choice, assignment, grant, policy } = a;
  const [catalog, setCatalog] = useState<Catalog>();
  const [manual, setManual] = useState("");
  const [preview, setPreview] = useState<Preview>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const active = useRef<AbortController | null>(null);
  useEffect(() => () => active.current?.abort(), []);
  useEffect(() => {
    if (!preview) return;
    const timer = setTimeout(
      () => {
        setPreview(undefined);
        setError("Review the test again. Confirmation expired.");
      },
      Math.max(0, Date.parse(preview.expiresAt) - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [preview]);
  if (!route?.hasCredential || !policy)
    return (
      <p>Select a shared connection with a saved key in AI setup first.</p>
    );
  const clusterId = policy.clusterId;
  const identity = { routeId: route.id, routeRev: route.revision };
  const live = ["anthropic", "gemini"].includes(route.kind ?? "");
  const discovery = live || route.kind === "openai";
  const local = isLocalProvider(route.kind);
  const modelIssue = modelIdError(route.kind, manual.trim());
  const verifiedModels = local
    ? a.reports.filter(
        (m) =>
          m.streaming &&
          (m.contextLimit ?? 0) >= 2 &&
          !modelIdError(route.kind, m.model),
      )
    : [];
  const choose = (model: string, limit?: number) => {
    setPreview(undefined);
    setError("");
    setManual("");
    pick({ ...choice, model, limit, assignmentId: undefined });
  };
  async function request(kind: "catalog" | "preview" | "confirm") {
    if (active.current) return;
    const c = new AbortController();
    active.current = c;
    setBusy(true);
    setError("");
    setPreview(undefined);
    const options = { clusterId, signal: c.signal };
    try {
      if (kind === "catalog") {
        setCatalog(undefined);
        const { data } = await apiPost<Catalog>(
          "/v1/ai/admin/models/discover",
          identity,
          options,
        );
        c.signal.throwIfAborted();
        if (!Array.isArray(data?.models)) throw Error();
        setCatalog(data);
      } else {
        if (!grant || !assignment || !choice.model) return;
        const operationId = preview?.operationId ?? uuidv4();
        const body = {
          ...identity,
          model: choice.model,
          grantId: grant.id,
          assignmentId: assignment.id || undefined,
          operationId,
        };
        if (kind === "preview") {
          const { data } = await apiPost<Preview>(
            "/v1/ai/admin/models/verify",
            body,
            options,
          );
          c.signal.throwIfAborted();
          if (
            !data?.confirmation ||
            !data.prompt ||
            !data.destination ||
            !(Date.parse(data.expiresAt) > Date.now())
          )
            throw Error();
          setPreview({ ...data, operationId });
        } else if (preview && Date.parse(preview.expiresAt) > Date.now()) {
          const { data } = await apiPost<{
            verified: boolean;
            usageKnown: boolean;
          }>(
            "/v1/ai/admin/models/verify",
            { ...body, confirmation: preview.confirmation },
            options,
          );
          c.signal.throwIfAborted();
          if (data?.verified !== true) throw Error();
          refresh(data.usageKnown === true);
        }
      }
    } catch (err) {
      if (!c.signal.aborted)
        setError(
          err instanceof ApiError &&
            err.reason === "catalog_unavailable" &&
            kind !== "catalog"
            ? "The model catalog could not be checked. No test was sent. Check the connection and try again."
            : kind === "confirm" &&
                !(err instanceof ApiError && err.status < 500)
              ? "The test may have been billed. Check usage before retrying."
              : explain(err),
        );
    } finally {
      active.current = null;
      if (!c.signal.aborted) setBusy(false);
    }
  }
  return (
    <section className="space-y-3 rounded-lg border border-border-subtle p-4">
      <h2 className="font-semibold text-text-primary">Choose a model</h2>
      <p className="text-text-secondary">
        {discovery
          ? "Fetch the model list from " +
            route.endpoint +
            " using the saved key. This sends no prompts or cluster data."
          : "Use the exact model or deployment ID approved for this connection."}
      </p>
      {local && (
        <>
          {verifiedModels.length > 0 && (
            <label className="block">
              Verified models
              <select
                className={input}
                value={
                  verifiedModels.some((m) => m.model === a.model) ? a.model : ""
                }
                onChange={(e) => {
                  const m = verifiedModels.find(
                    (item) => item.model === e.currentTarget.value,
                  );
                  if (m) choose(m.model, m.contextLimit ?? undefined);
                }}
              >
                <option value="" disabled>
                  Choose a verified model
                </option>
                {verifiedModels.map((m) => (
                  <option key={m.model} value={m.model}>
                    {m.model} · {m.contextLimit?.toLocaleString()} tokens
                  </option>
                ))}
              </select>
            </label>
          )}
          {a.localIssue ? (
            <Alert>{a.localIssue}</Alert>
          ) : (
            <LocalModelGuide
              key={a.model}
              route={route}
              model={a.model}
              verified={a.verified}
            />
          )}
        </>
      )}
      {discovery && (
        <Button
          size="sm"
          variant={a.model ? "secondary" : "primary"}
          disabled={busy}
          onClick={() => void request("catalog")}
        >
          Fetch models
        </Button>
      )}
      {catalog &&
        (catalog.models.length ? (
          <label className="block">
            Discovered models
            <select
              className={input}
              disabled={busy}
              value={
                catalog.models.some((m) => m.model === a.model) ? a.model : ""
              }
              onChange={(e) => {
                const m = catalog.models.find(
                  (item) => item.model === e.currentTarget.value,
                );
                if (m) choose(m.model, m.contextLimit);
              }}
            >
              <option value="">Select a model</option>
              {catalog.models.map((m) => (
                <option key={m.model} value={m.model}>
                  {m.model}
                </option>
              ))}
            </select>
          </label>
        ) : (
          <p role="status">No models returned. Enter an approved ID below.</p>
        ))}
      {catalog?.partial && (
        <p role="status">
          Only part of the catalog is available. You can also enter the exact
          ID.
        </p>
      )}
      <details open={!discovery || !!catalog?.manual || undefined}>
        <summary className="cursor-pointer text-sm text-text-secondary">
          Enter a model manually
        </summary>
        <div className="mt-2 flex flex-wrap items-end gap-2">
          <label className="min-w-0 grow">
            Enter model ID manually
            <input
              className={input}
              disabled={busy}
              value={manual}
              // Validate the entire local ID. Native truncation can silently change a tag.
              maxLength={local ? undefined : 192}
              onChange={(e) => {
                setManual(e.currentTarget.value);
                setPreview(undefined);
              }}
            />
          </label>
          <Button
            size="sm"
            variant="secondary"
            disabled={busy || !manual.trim() || !!modelIssue}
            onClick={() => choose(manual.trim())}
          >
            Use this model
          </Button>
        </div>
        {modelIssue && <p role="alert">{modelIssue}</p>}
      </details>
      {a.model && (
        <p>
          Selected <strong>{a.model}</strong>
          {a.limit
            ? " · " + a.limit.toLocaleString() + " token reservation"
            : ""}
          .{" "}
          {assignment
            ? "Saved in cluster grants."
            : "Save this model in a cluster grant to keep your choice."}
        </p>
      )}
      {!live && !local && !a.verified && (
        <p className="text-text-secondary">
          Automatic verification is unavailable for this provider. Ask an
          installation operator to import a verified report for this exact model
          and connection revision.
        </p>
      )}
      {a.model && !a.localIssue && !assignment && (
        <Button size="sm" onClick={() => go("Cluster grants")}>
          {grant ? "Manage assignments" : "Continue to access"}
        </Button>
      )}
      {a.model && a.verified && (
        <p role="status">
          Streaming and the context limit are verified for this revision. No
          test needed.
        </p>
      )}
      {!a.verified &&
        live &&
        a.active &&
        (!preview ? (
          <div className="space-y-2">
            <p>
              Review a fixed test for this model. Only an administrator included
              in the grant can approve it. A test can incur a charge.
            </p>
            <Button disabled={busy} onClick={() => void request("preview")}>
              Review test
            </Button>
          </div>
        ) : (
          <div className="space-y-2 rounded-lg border border-border-subtle p-3">
            <h3 className="font-semibold">Approve one billable test</h3>
            <p>
              Send “{preview.prompt}” to {preview.destination} using{" "}
              {choice.model}. The model catalog is rechecked first. No cluster
              data is included.
            </p>
            <p>
              Up to {preview.inputTokens} input tokens, {preview.outputTokens}{" "}
              output tokens and {preview.bytes} request bytes. Expires at{" "}
              {new Date(preview.expiresAt).toLocaleTimeString()}.
            </p>
            <div className="flex flex-wrap gap-2">
              <Button disabled={busy} onClick={() => void request("confirm")}>
                Approve and run once
              </Button>
              <Button variant="secondary" onClick={() => setPreview(undefined)}>
                Cancel test
              </Button>
            </div>
          </div>
        ))}
      {busy && <p role="status">Checking the selected connection…</p>}
      {error && <Alert>{error}</Alert>}
    </section>
  );
}
