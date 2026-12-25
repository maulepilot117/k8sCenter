import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError, api } from "@/lib/api.ts";
import { type PinnedScope, watchScope } from "@/src/lib/ai-session.ts";
import type { Values } from "./remote-tools.ts";

export type Mapping =
  | { value: number | boolean }
  | { from: string; field: string };
export interface Step {
  id: string;
  toolId: string;
  digest: string;
  timeout: number;
  inputs: Record<string, Mapping>;
}
export interface Definition {
  id: string;
  version: number;
  actors: string[];
  budget: number;
  steps: Step[];
}
export interface Revision extends Definition {
  nextVersion?: number;
  state: "active" | "disabled" | "superseded";
  reviewer: string;
  createdAt: string;
}
export interface Result {
  step: string;
  toolId: string;
  digest: string;
  output?: Values;
}
export interface WorkflowRun {
  id: string;
  workflowId: string;
  version: number;
  state:
    | "ready"
    | "running"
    | "paused"
    | "completed"
    | "cancelled"
    | "failed"
    | "expired";
  next: number;
  spent: number;
  budget: number;
  results: Result[] | null;
  createdAt: string;
  expiresAt: string;
  epoch: number;
}
export const identifier = "[a-z][a-z0-9\\-]{0,47}";
export function revisionPath(revision: Revision) {
  if (
    !new RegExp(`^${identifier}$`).test(revision.id) ||
    !Number.isSafeInteger(revision.version) ||
    revision.version < 1
  )
    throw new ApiError(409, 409);
  return `${revision.id}/${revision.version}`;
}
export const exhaustedBudget =
  "Pausing does not refund reserved time. Too little time remains for this step. Cancel and start a new run.";
function failure(error: unknown) {
  if (error instanceof ApiError) {
    switch (error.status) {
      case 400:
        return "Check the workflow IDs, version, account permissions, mappings and time budget.";
      case 401:
      case 403:
      case 404:
        return "Workflow access has changed. Refresh and check your tool credentials.";
      case 409:
        return "The workflow, run or credential changed or expired. Check Remote tools and refresh before trying again.";
      case 422:
        return exhaustedBudget;
      case 429:
        return "Too many requests. Wait a moment before refreshing.";
    }
  }
  return "Could not verify the outcome. Refresh history before trying again.";
}
type Request = <T>(path: string, body?: object) => Promise<T>;

// Serialize user actions. Only a pause or cancel can interrupt an invocation.
// In that case suppress late results even if the transport ignores abort.
export function useWorkflowRequest({ clusterId, key }: PinnedScope) {
  const [busy, setBusy] = useState("");
  const [error, setError] = useState("");
  const pending = useRef<{ name: string; controller: AbortController } | null>(
    null,
  );
  const inflight = useRef(new Set<AbortController>());
  useEffect(() => {
    const controllers = inflight.current;
    return () => {
      pending.current = null;
      for (const controller of controllers) controller.abort();
      controllers.clear();
    };
  }, []);
  const run = useCallback(
    async (
      name: string,
      action: (request: Request) => Promise<void>,
      onFailure?: (err: unknown) => void,
    ) => {
      if (
        pending.current &&
        (pending.current.name !== "invoke" ||
          !(name === "cancel" || name === "pause"))
      )
        return;
      // A disconnect can fail a running step. Keep its transport alive until
      // the control has landed, but relinquish ownership of the UI now.
      const interrupted = pending.current?.controller;
      const controller = new AbortController();
      inflight.current.add(controller);
      pending.current = { name, controller };
      const release = watchScope(key, controller);
      const timer = window.setTimeout(() => controller.abort(), 30000);
      setBusy(name);
      setError("");
      const request: Request = async <T>(path: string, body?: object) => {
        const { signal } = controller;
        signal.throwIfAborted();
        const response = await api<T>(`/v1/ai/${path}`, {
          method: body === undefined ? "GET" : "POST",
          body: JSON.stringify(body),
          clusterId,
          signal,
          redirect: "error",
          cache: "no-store",
        });
        signal.throwIfAborted();
        if (pending.current?.controller !== controller)
          throw new Error("Superseded");
        return response.data;
      };
      try {
        await action(request);
        interrupted?.abort();
      } catch (err) {
        if (pending.current?.controller === controller) {
          setError(failure(err));
          onFailure?.(err);
        }
      } finally {
        window.clearTimeout(timer);
        release();
        inflight.current.delete(controller);
        if (pending.current?.controller === controller) {
          pending.current = null;
          setBusy("");
        }
      }
    },
    [clusterId, key],
  );
  return { run, busy, error, clearError: () => setError("") };
}
