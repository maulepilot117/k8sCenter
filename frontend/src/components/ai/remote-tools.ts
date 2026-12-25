import { useCallback, useEffect, useRef, useState } from "react";
import { validThread } from "@/lib/ai-api.ts";
import { ApiError, api } from "@/lib/api.ts";
import { type PinnedScope, watchScope } from "@/src/lib/ai-session.ts";

export const protocol = "2026-07-28";
export const pageSize = 25;
export type Values = Record<string, number | boolean>;
export type Fields = Record<string, { type: "integer" | "boolean" }>;
export interface RemoteTool {
  id: string;
  name: string;
  state: "active" | "quarantined" | "disabled";
  endpoint: string;
  serverName: string;
  serverVersion: string;
  definition: {
    inputSchema: { properties: Fields };
    outputSchema: { properties: Fields };
  };
  protocol: string;
  digest: string;
  credentialVersion?: number;
  credentialRevision?: number;
  reviewedAt: string;
  reviewer?: string;
  serverActors?: string[];
  toolActors?: string[];
  serverReview?: string;
  toolReview?: string;
  changedAt?: string;
  changedBy?: string;
}
function toolError(err: unknown) {
  if (err instanceof ApiError) {
    switch (err.status) {
      case 400:
        return "Check the submitted fields against the tool requirements.";
      case 401:
      case 403:
      case 404:
        return "Access to these tools has changed. Refresh to check your permissions.";
      case 409:
        return "The approval, credential or preview changed or expired. Refresh and review again.";
      case 429:
        return "Too many requests. Wait a moment before refreshing.";
      case 502:
        return "The server failed or returned an unsafe response. Refresh to check whether the tool is still approved.";
    }
  }
  return "Could not verify the result. Check your connection and refresh the tool list.";
}
type Request = <T>(
  suffix: string,
  method: "GET" | "POST" | "DELETE",
  body?: object | string,
) => Promise<T>;
type Run = (
  action: (request: Request) => Promise<void>,
  opts?: { refresh?: number; silent?: boolean },
) => Promise<void>;

// Only list reads are automatic. A new action supersedes a background
// recheck, never another write. Losing access removes the entire tool editor.
export function useToolList({ clusterId, key }: PinnedScope, admin: boolean) {
  const [rows, setRows] = useState<RemoteTool[]>();
  const [offset, setOffset] = useState(0);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const pending = useRef<{
    controller: AbortController;
    silent: boolean;
  } | null>(null);
  const run: Run = useCallback(
    async (action, { refresh, silent = false } = {}) => {
      if (pending.current) {
        if (!pending.current.silent || silent) return;
        pending.current.controller.abort();
      }
      const controller = new AbortController();
      pending.current = { controller, silent };
      const { signal } = controller;
      const release = watchScope(key, controller);
      const timeout = window.setTimeout(() => controller.abort(), 30000);
      if (!silent) {
        setBusy(true);
        setError("");
      }
      const request: Request = async <T>(
        suffix: string,
        method: string,
        body?: object | string,
      ) => {
        signal.throwIfAborted();
        const result = await api<T>(
          `/v1/ai/${admin ? "admin/" : ""}tools/mcp${suffix}`,
          {
            clusterId,
            signal,
            method,
            redirect: "error",
            cache: "no-store",
            body: typeof body === "string" ? body : JSON.stringify(body),
          },
        );
        signal.throwIfAborted();
        return result.data;
      };
      try {
        await action(request);
        signal.throwIfAborted();
        if (refresh !== undefined) {
          const list = await request<RemoteTool[]>(`?offset=${refresh}`, "GET");
          signal.throwIfAborted();
          setRows(
            (list ?? []).filter(
              (t) =>
                validThread(t.id) &&
                (admin || (t.state === "active" && t.protocol === protocol)),
            ),
          );
          setOffset(refresh);
        }
      } catch (err) {
        if (pending.current?.controller === controller) {
          setError(toolError(err));
          if (!(admin && err instanceof ApiError && err.status === 400))
            setRows(undefined);
        }
      } finally {
        window.clearTimeout(timeout);
        release();
        if (pending.current?.controller === controller) {
          pending.current = null;
          setBusy(false);
        }
      }
    },
    [admin, clusterId, key],
  );
  const load = useCallback(
    (page: number, silent = false) =>
      run(async () => {}, { refresh: page, silent }),
    [run],
  );
  useEffect(() => {
    void load(0);
    return () => {
      pending.current?.controller.abort();
      pending.current = null;
    };
  }, [load]);
  useEffect(() => {
    if (!rows) return;
    const recheck = () => {
      if (!document.hidden) void load(offset, true);
    };
    const timer = window.setInterval(recheck, 15000);
    document.addEventListener("visibilitychange", recheck);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", recheck);
    };
  }, [load, offset, rows]);
  return { rows, offset, busy, error, run, load };
}
export type ToolList = ReturnType<typeof useToolList>;
