import { useState } from "react";
import type { Connection } from "@/lib/ai-editors.ts";

export function isLocalProvider(kind?: string) {
  return kind === "lm-studio" || kind === "ollama" || kind === "vllm";
}
export function localEndpointError(value: string) {
  if (!value.trim()) return "";
  if (!/^https:\/\//i.test(value.trim()))
    return "Use HTTPS. If the server only offers HTTP, put a TLS proxy in front of it.";
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    return "Enter a valid HTTPS base URL.";
  }
  if (url.username || url.password || /[%?#\\@\s]/.test(value.trim()))
    return "Remove credentials, query parameters and fragments from the URL.";
  if (
    /^(localhost\.?$|127\.|0\.0\.0\.0$|\[::1?\]$)/.test(url.hostname) ||
    url.hostname.endsWith(".localhost")
  )
    return "Use a host reachable from the cluster. A loopback address points to the backend pod.";
  return "";
}

// An operator may have approved a proxy mounted at an operation-like path.
export function localEndpointWarning(value: string) {
  const path = value.trim().replace(/^https:\/\/[^/]+/i, "");
  return /\/(chat\/completions|models|api\/(chat|tags))\/?$/.test(path)
    ? "Check the base URL. Keep this suffix only if it is part of the approved proxy path. k8sCenter appends the operation."
    : "";
}

export function modelIdError(kind: string | undefined, model: string) {
  if (!isLocalProvider(kind) || !model) return "";
  if (model.length > 256)
    return "Use a model ID of at most 256 characters, including its tag.";
  // Mirror GatewayEndpoint and the stricter localOllamaModel adapter.
  if (kind === "ollama") {
    const [name, tag = ""] = model.toLowerCase().split(":");
    if (
      !/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}(:[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,79})?$/.test(
        model,
      ) ||
      name === "pull" ||
      name.endsWith("-cloud") ||
      tag === "local" ||
      tag === "cloud" ||
      tag.endsWith("-cloud")
    )
      return "Use a bare local name and optional tag such as demo:latest. Registry paths and source overrides are unsupported.";
    return "";
  }
  if (model.includes("\\"))
    return "Use a forward slash (/) in model IDs, for example org/model.";
  if (
    !/^[A-Za-z0-9][A-Za-z0-9._/-]{0,190}(:[A-Za-z0-9_.-]+)?$/.test(model) ||
    /\/\/|\/\.\.|\/$/.test(model)
  )
    return "Copy the exact model ID, including its tag if present. Avoid spaces and empty path segments.";
  return "";
}
export function LocalProviderGuide({
  kind,
  simple,
}: {
  kind: string;
  simple?: boolean;
}) {
  return (
    <aside className="space-y-2 rounded-lg border border-border-subtle p-3 text-sm text-text-secondary md:col-span-2">
      <h3 className="font-semibold text-text-primary">
        Connect a local model server
      </h3>
      <p>
        {kind === "ollama"
          ? "Use the native base, for example https://models.example. k8sCenter adds /api/chat."
          : "Include the API version, for example https://models.example/v1. k8sCenter adds /chat/completions."}
      </p>
      <p>
        For a private address, have the installation operator approve the exact
        HTTPS base, pinned IPs and any private CA in destinations.json before
        saving. Leave Trust reference blank for automatic detection.
      </p>
      <details>
        <summary className="cursor-pointer font-medium">
          Private destination example
        </summary>
        <pre className="mt-2 whitespace-pre-wrap break-all text-xs">
          {JSON.stringify(
            [
              {
                endpoint:
                  kind === "ollama"
                    ? "https://models.example"
                    : "https://models.example/v1",
                addresses: ["10.0.0.10"],
              },
            ],
            null,
            2,
          )}
        </pre>
        <p>
          Replace the example values. Add caPem for a private CA. Merge with
          existing entries in the Secret named by ai.destinationsSecret and
          restart the backend.
        </p>
      </details>
      {kind === "ollama" && (
        <p>
          Ollama requires a private destination even with a token. Disable cloud
          features on the host before approving local-only access.
        </p>
      )}
      <p>
        Save a dedicated token in your password manager.{" "}
        {simple
          ? "The server checks model access when you select a model."
          : "The operator will need its SHA-256 digest for approval."}{" "}
        k8sCenter won’t display the token again.
      </p>
      <p>
        Only for an approved private server deliberately configured without
        authentication, enter <code>no-auth</code> as the API key. A blank key
        creates a template without shared access.
      </p>
    </aside>
  );
}

export function LocalModelGuide({
  route,
  model,
  verified,
}: {
  route: Connection;
  model: string;
  verified: boolean;
}) {
  const [none, setNone] = useState(false);
  const internal = route.trustRef === "internal";
  const identity = {
    connectionId: route.id,
    connectionRevision: route.revision,
    kind: route.kind,
    model,
  };
  return (
    <div className="space-y-2 text-sm text-text-secondary">
      <p>
        {route.kind === "lm-studio"
          ? "Copy the loaded model ID from LM Studio’s Developer tab."
          : route.kind === "ollama"
            ? "Copy the exact model name and tag from ollama list."
            : "Copy the served model name from vLLM."}{" "}
        Only verified models for this connection revision are listed here. The
        server’s private inventory stays on the host.
      </p>
      {model && (
        <details className="rounded-lg border border-border-subtle p-3">
          <summary className="cursor-pointer font-semibold text-text-primary">
            Operator instructions for {model} · v{route.revision}
          </summary>
          <div className="mt-3 space-y-3">
            <p className="break-all">
              Confirm the model and endpoint independently before using these
              templates for {route.endpoint}.
            </p>
            {!verified && (
              <>
                <h3 className="font-semibold">
                  Verify streaming and context size
                </h3>
                <p>
                  Send a synthetic streaming prompt to this model over trusted
                  HTTPS.{" "}
                  {internal && none
                    ? "Omit the authorization header."
                    : "Use the dedicated token."}{" "}
                  Confirm the response model, text and stream completion. Check
                  the loaded context size on the host. Only mark tools supported
                  after a separate tool proposal test without executing it.
                </p>
                <pre
                  aria-label="Model report template"
                  className="whitespace-pre-wrap break-all text-xs"
                >
                  {JSON.stringify(
                    {
                      ...identity,
                      observedAt: "<UTC timestamp>",
                      streaming: null,
                      contextLimit: null,
                      tools: null,
                      usageSupport: null,
                      structuredOutput: null,
                    },
                    null,
                    2,
                  )}
                </pre>
                <p className="break-words">
                  Fill in the timestamp, streaming result and numeric context
                  limit. Leave untested optional capabilities null. With
                  KUBECENTER_AI_MODEL_DATABASE_URL set securely, run{" "}
                  <code>go run ./cmd/import-ai-model &lt; report.json</code>{" "}
                  from backend/. This imports observations without calling the
                  provider.
                </p>
              </>
            )}
            <h3 className="font-semibold">Approve the exact route</h3>
            {internal && (
              <label className="flex items-center gap-2">
                <input
                  type="checkbox"
                  checked={none}
                  onChange={(e) => setNone(e.currentTarget.checked)}
                />{" "}
                This private connection uses the no-auth sentinel
              </label>
            )}
            <pre
              aria-label="Provider approval template"
              className="whitespace-pre-wrap break-all text-xs"
            >
              {JSON.stringify(
                {
                  routes: [
                    {
                      routeId: route.id,
                      revision: route.revision,
                      model,
                      kind: route.kind,
                      endpoint: route.endpoint,
                      auth: internal && none ? "none" : "bearer",
                      credentialSHA256: "<64 hex characters>",
                      ...(route.kind === "ollama" ? { localOnly: true } : {}),
                    },
                  ],
                },
                null,
                2,
              )}
            </pre>
            <p>
              Use the SHA-256 hex digest of{" "}
              {internal && none ? "the literal no-auth" : "the exact token"}{" "}
              without a newline. Never put the token in either file. Merge the
              entry into bindings.json in the Secret named by
              ai.investigationBindingsSecret. Restart the backend, refresh AI
              Settings and select Check access.
            </p>
          </div>
        </details>
      )}
    </div>
  );
}
