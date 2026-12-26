import { useEffect, useRef, useState } from "react";
import { ApiError } from "./api.ts";

export const providerNames: Record<string, string> = {
  litellm: "LiteLLM",
  openrouter: "OpenRouter",
  openai: "OpenAI",
  anthropic: "Anthropic",
  gemini: "Google Gemini",
  "azure-openai": "Azure OpenAI",
  bedrock: "Amazon Bedrock",
  "vertex-ai": "Vertex AI",
  ollama: "Ollama",
  "lm-studio": "LM Studio",
  vllm: "vLLM",
  custom: "Custom endpoint",
};
export interface Connection {
  id: string;
  revision: number;
  shared: boolean;
  kind?: string;
  endpoint?: string;
  trustRef?: string;
  allowPersonal?: boolean;
  templateId?: string;
  templateRev?: number;
  hasCredential?: boolean;
}
export interface ToolRef {
  id: string;
  version: number;
}
export interface Tool extends ToolRef {
  field: string;
  kind: string;
  effect: string;
  verbs: string[];
  destinations: string[];
  maxBytes: number;
  maxSeconds: number;
  inputSchema: unknown;
  outputSchema: unknown;
}
export interface AgentConfig {
  name: string;
  description: string;
  instructions: string;
  clusterId: string;
  bindingId: string;
  routeId: string;
  routeRev: number;
  model: string;
  profile: string;
  groups: string[] | null;
  actorIds: string[] | null;
  namespaces: string[] | null;
  fields: string[] | null;
  memorySources: string[] | null;
  tools: ToolRef[] | null;
  maxLevel: number;
  maxCalls: number;
  maxSeconds: number;
  maxOutputTokens?: number;
  maxBytes: number;
}
export interface AgentRevision {
  // Only supplied on catalog heads with a newer draft.
  publication?: AgentRevision;
  id: string;
  revision: number;
  activeRev: number;
  state: "draft" | "published" | "disabled";
  action: string;
  config: AgentConfig;
  sourceId?: string;
  sourceRev?: number;
  ownerId: string;
  publisherId: string;
  createdAt: string;
  changed: string[] | null;
}
export function agentConfig(): AgentConfig {
  return {
    name: "",
    description: "",
    instructions: "",
    clusterId: "",
    bindingId: "",
    routeId: "",
    routeRev: 0,
    model: "",
    profile: "balanced",
    actorIds: [],
    groups: [],
    namespaces: [],
    fields: ["status", "event"],
    tools: [],
    memorySources: [],
    maxLevel: 1,
    maxCalls: 6,
    maxSeconds: 0,
    maxBytes: 1048576,
  };
}
export function effectiveTools(config: AgentConfig, tools: Tool[]) {
  return tools.filter(
    (t) =>
      config.fields?.includes(t.field) &&
      config.tools?.some((r) => r.id === t.id && r.version === t.version),
  );
}
export function connectionLabel(c: Connection) {
  return (
    [providerNames[c.kind ?? ""] ?? c.kind, c.endpoint]
      .filter(Boolean)
      .join(" · ") || c.id
  );
}
export function connectionPayload(
  form: FormData,
  admin: boolean,
  revision: number,
  connections: Connection[],
) {
  const credential = String(form.get("credential") ?? "");
  const base = { operationId: crypto.randomUUID(), revision, credential };
  if (
    credential.trim() !== credential ||
    new TextEncoder().encode(credential).length > 16384
  )
    throw new Error("invalid credential");
  if (!admin) {
    const template = connections.find(
      (c) => c.shared && c.allowPersonal && c.id === form.get("templateId"),
    );
    if (!template || !credential) throw new Error("invalid template");
    return { ...base, templateId: template.id, templateRev: template.revision };
  }
  const endpoint = String(form.get("endpoint") ?? "").trim();
  const kind = String(form.get("kind"));
  const url = new URL(endpoint);
  if (
    !Object.hasOwn(providerNames, kind) ||
    url.username ||
    url.password ||
    endpoint.includes("?") ||
    endpoint.includes("#") ||
    !["https:", "http:"].includes(url.protocol) ||
    (!credential && revision > 0 && !form.has("clearKey"))
  )
    throw new Error("invalid connection");
  return {
    ...base,
    endpoint,
    kind,
    trustRef: String(form.get("trustRef") ?? "").trim(),
    allowPersonal: form.has("allowPersonal"),
  };
}

// The server or transport error may contain echoed inputs. Do not display it.
export function editorError(error: unknown) {
  if (error instanceof ApiError) {
    if (error.reason === "grant_target_changed")
      return "A selected resource changed or is no longer readable. Check your access and reselect the resource in the shared grant.";
    if (error.reason === "budget_exceeded")
      return "AI budget exhausted. Check the current limits and renewal date.";
    switch (error.status) {
      case 403:
        return "Access denied. Check your permissions and the cluster grant.";
      case 404:
      case 409:
        return "This revision is no longer available. Reload settings and review the latest configuration.";
      case 429:
        return "Too many requests. Wait a moment before trying again.";
      case 503:
        return "AI is unavailable. Check the installation and try again.";
      case 400:
      case 422:
        return "Check the configuration, destination policy and required fields.";
    }
  }
  if (typeof navigator !== "undefined" && navigator.onLine === false)
    return "You are offline. Reconnect and reload settings before retrying.";
  return "The request could not be confirmed. Reload settings before retrying.";
}

// Cancel requests and ignore late completions when the operator changes scope.
export function useEditorRequest() {
  const active = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  useEffect(() => () => active.current?.abort(), []);
  async function run<T>(
    request: (signal: AbortSignal) => Promise<T>,
    success: (data: T) => void,
  ) {
    if (active.current) return;
    const c = new AbortController();
    active.current = c;
    setBusy(true);
    setError("");
    try {
      const result = await request(c.signal);
      if (!c.signal.aborted) success(result);
    } catch (e) {
      if (!c.signal.aborted) setError(editorError(e));
    } finally {
      active.current = null;
      if (!c.signal.aborted) setBusy(false);
    }
  }
  return { run, busy, error, setError };
}
