import { validThread } from "@/lib/ai-api.ts";
import { ApiError, api } from "@/lib/api.ts";
import type { PinnedScope } from "@/src/lib/ai-session.ts";

export const kinds = {
  preference: "Personal instruction",
  runbook: "Runbook",
  fact: "Infrastructure fact",
  share: "Shared investigation",
};

export interface Entry {
  kind: keyof typeof kinds;
  content: string;
  sourceIds?: string[];
  audience: { users?: string[]; groups?: string[] };
}
export interface Owned {
  id: string;
  revision: number;
  investigationId?: string;
}
export interface Memory extends Entry, Owned {
  ownerId: string;
  clusterId: string;
  generation: string;
  observedAt: string;
  expiresAt: string;
}
export interface Timeline {
  share: Memory;
  evidence: { kind: string; target: string }[];
  annotations: { authorId: string; content: string; createdAt: string }[];
  report?: string;
}
function identifier(id?: string) {
  if (!id || !validThread(id)) throw new ApiError(400, 400);
  return id;
}

export function knowledge(
  scope: PinnedScope,
  signal: AbortSignal,
  actor: string,
) {
  const request = async <T>(
    path: string,
    method = "GET",
    payload?: object,
    key?: string,
  ) => {
    signal.throwIfAborted();
    const { data } = await api<T>(`/v1/ai/${path}`, {
      clusterId: scope.clusterId,
      signal,
      method,
      cache: "no-store",
      body: payload ? JSON.stringify(payload) : undefined,
      headers: key ? { "Idempotency-Key": key } : undefined,
    });
    signal.throwIfAborted();
    return data;
  };
  function check(item: Memory, id?: string) {
    if (
      (id && id !== item.id) ||
      !validThread(item.id) ||
      item.clusterId !== scope.clusterId ||
      item.generation !== scope.generation ||
      !(Date.parse(item.expiresAt) > Date.now()) ||
      (item.kind === "preference" && item.ownerId !== actor)
    )
      throw new ApiError(404, 404);
    return item;
  }
  return {
    list: async (query: string, page: number) => {
      const rows = await (query || page > 0
        ? request<Memory[]>("memory/search", "POST", { query, page })
        : request<Memory[]>("memory"));
      return (rows ?? []).map((row) => check(row));
    },
    owned: async (after?: string) =>
      (await request<Owned[]>(
        `memory/owned${after ? `?after=${identifier(after)}` : ""}`,
      )) ?? [],
    read: async (id: string, exporting = false) =>
      check(
        await request<Memory>(
          `memory/${identifier(id)}${exporting ? "/export" : ""}`,
        ),
        id,
      ),
    save: async (input: Entry, prior?: Memory, key?: string) => {
      const share = input.kind === "share";
      const path = share
        ? `investigations/${identifier(input.sourceIds?.[0])}/shares`
        : "memory";
      const payload = share
        ? { content: input.content, audience: input.audience }
        : input;
      const saved = prior
        ? await request<Memory>(`${path}/${identifier(prior.id)}`, "PATCH", {
            ...payload,
            revision: prior.revision,
          })
        : await request<Memory>(path, "POST", payload, key);
      return check(saved, prior?.id);
    },
    remove: (row: Owned) =>
      request(
        (row.investigationId
          ? `investigations/${identifier(row.investigationId)}/shares/`
          : "memory/") + identifier(row.id),
        "DELETE",
        { revision: row.revision },
      ),
    team: async (
      item: Memory,
      action: "timeline" | "annotations" | "exports" = "timeline",
      content?: string,
    ) => {
      const source = identifier(item.sourceIds?.[0]);
      const base = `investigations/${source}/`;
      const result =
        action === "timeline"
          ? await request<Timeline>(
              `${base}timeline?share=${identifier(item.id)}`,
            )
          : await request<Timeline>(base + action, "POST", {
              shareId: item.id,
              revision: item.revision,
              content,
            });
      check(result.share, item.id);
      if (
        result.share.kind !== "share" ||
        result.share.sourceIds?.[0] !== source ||
        (action === "exports" &&
          (item.revision !== result.share.revision || !result.report))
      )
        throw new ApiError(409, 409);
      return result;
    },
  };
}
export type KnowledgeClient = ReturnType<typeof knowledge>;

export function download(name: string, content: string) {
  const url = URL.createObjectURL(
    new Blob([content], { type: "text/plain;charset=utf-8" }),
  );
  const anchor = document.createElement("a");
  anchor.href = url;
  anchor.download = name;
  anchor.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}
