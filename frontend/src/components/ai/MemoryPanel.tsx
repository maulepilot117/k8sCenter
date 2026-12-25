import { useCallback, useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ApiError } from "@/lib/api.ts";
import { useAuth } from "@/lib/auth.ts";
import { type PinnedScope, watchScope } from "@/src/lib/ai-session.ts";
import { Glyph, iconButton } from "./Conversation.tsx";
import { caption, field, InvestigationTeam } from "./InvestigationTeam.tsx";
import {
  download,
  type KnowledgeClient,
  kinds,
  knowledge,
  type Memory,
  type Owned,
  type Timeline,
} from "./knowledge.ts";
import { MemoryEditor } from "./MemoryEditor.tsx";

interface Props {
  scope: PinnedScope;
  thread?: string;
  onUse?: (id: string) => void;
}

type View =
  | { kind: "list"; rows: Memory[]; query: string; page: number }
  | { kind: "owned"; rows: Owned[] }
  | { kind: "create" | "invite" | "empty" }
  | { kind: "edit"; item: Memory }
  | { kind: "detail"; item: Memory; timeline?: Timeline };

export function MemoryPanel(props: Props) {
  const [panel, setPanel] = useState<"invite" | "list">();
  return (
    <>
      <Button variant="secondary" size="sm" onClick={() => setPanel("list")}>
        Memory
      </Button>
      {props.thread && (
        <Button
          variant="secondary"
          size="sm"
          onClick={() => setPanel("invite")}
        >
          Share investigation
        </Button>
      )}
      {panel && (
        <Library
          key={props.scope.key}
          {...props}
          initial={panel}
          close={() => setPanel(undefined)}
        />
      )}
    </>
  );
}

async function inspect(api: KnowledgeClient, item: Memory): Promise<View> {
  if (item.kind !== "share") return { kind: "detail", item };
  const timeline = await api.team(item);
  return { kind: "detail", item: timeline.share, timeline };
}
function list(query = "", page = 0) {
  return async (api: KnowledgeClient): Promise<View> => ({
    kind: "list",
    query,
    page,
    rows: await api.list(query, page),
  });
}

function libraryError(error: unknown) {
  if (error instanceof ApiError) {
    switch (error.status) {
      case 400:
        return "Check the audience, sources and content. Remove any sensitive values.";
      case 401:
      case 403:
      case 404:
        return "This item or one of its sources is unavailable. Regenerate using evidence you can access.";
      case 409:
        return "This item changed. Reopen it to review the latest revision.";
      case 429:
        return "Too many requests. Try again in a moment.";
      case 507:
        return "The retained content limit is full. Forget an item before saving.";
    }
  }
  return "Could not confirm the result. Retry an unchanged invitation with the same form, or check your owned items.";
}

function Library({
  scope,
  thread,
  initial,
  onUse,
  close,
}: Props & { initial: "invite" | "list"; close: () => void }) {
  const actor = useAuth().user.value?.id ?? "";
  const dialog = useRef<HTMLDialogElement>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const confirm = useRef<HTMLParagraphElement>(null);
  const active = useRef<AbortController | null>(null);
  const checking = useRef(false);
  const [view, setView] = useState<View>({
    kind: initial === "list" ? "empty" : "invite",
  });
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [search, setSearch] = useState("");
  const [removing, setRemoving] = useState<Owned>();
  const { key, clusterId, generation } = scope;
  const run = useCallback(
    async (
      action: (api: KnowledgeClient) => Promise<View> | Promise<void>,
      opts: { silent?: boolean; keepDraft?: boolean } = {},
    ) => {
      // User actions take precedence over periodic revalidation.
      if (active.current) {
        if (!checking.current || opts.silent) return;
        active.current.abort();
      }
      checking.current = !!opts.silent;
      const controller = new AbortController();
      active.current = controller;
      const release = watchScope(key, controller);
      const signal = controller.signal;
      const timeout = window.setTimeout(() => controller.abort(), 12000);
      if (!opts.silent) setBusy(true);
      setError("");
      try {
        const result = await action(
          knowledge({ key, clusterId, generation }, signal, actor),
        );
        signal.throwIfAborted();
        if (result) {
          setView(result);
          if (!opts.silent) setRemoving(undefined);
        }
      } catch (err) {
        if (active.current === controller) {
          setError(libraryError(err));
          if (!opts.keepDraft) {
            setView({ kind: "empty" });
            setRemoving(undefined);
          }
        }
      } finally {
        window.clearTimeout(timeout);
        release();
        if (active.current === controller) {
          active.current = null;
          setBusy(false);
        }
      }
    },
    [key, clusterId, generation, actor],
  );
  const cancel = useCallback(() => {
    active.current?.abort();
    active.current = null;
    setRemoving(undefined);
    setBusy(false);
    setError("");
  }, []);
  useEffect(() => {
    const node = dialog.current;
    node?.showModal();
    if (initial === "list") void run(list());
    return () => {
      active.current?.abort();
      active.current = null;
      node?.close();
    };
  }, [initial, run]);
  useEffect(() => {
    if (view.kind !== "empty") {
      heading.current?.focus();
      dialog.current?.scrollTo?.(0, 0);
    }
  }, [view.kind]);
  useEffect(() => {
    if (removing) confirm.current?.focus();
  }, [removing]);

  // Hold only a visible page or an open record. While the tab is hidden,
  // drop the inspected text, comments, editor and any in-flight response.
  useEffect(() => {
    const protect = () => {
      cancel();
      if (view.kind === "create" || view.kind === "invite") return;
      setSearch("");
      setView({ kind: "empty" });
      if (!document.hidden) void run(list());
    };
    document.addEventListener("visibilitychange", protect);
    return () => document.removeEventListener("visibilitychange", protect);
  }, [cancel, run, view.kind]);

  // Reauthorize even an idle viewer. Check an edit against its exact
  // revision and never silently change the audience of a pending comment.
  useEffect(() => {
    if (view.kind !== "list" && view.kind !== "detail" && view.kind !== "edit")
      return;
    const items = view.kind === "list" ? view.rows : [view.item];
    if (!items.length) return;
    const expires = Math.min(...items.map((i) => Date.parse(i.expiresAt)));
    const expiry =
      expires - Date.now() < 2147483647
        ? window.setTimeout(
            () => {
              cancel();
              setView({ kind: "empty" });
              setError("An item expired. Reload memory to continue.");
            },
            Math.max(0, expires - Date.now()),
          )
        : undefined;
    const timer = window.setInterval(() => {
      if (document.hidden) return;
      if (view.kind === "list") {
        void run(list(view.query, view.page), { silent: true });
        return;
      }
      void run(
        async (api) => {
          const fresh = await api.read(view.item.id);
          if (fresh.revision !== view.item.revision)
            throw new ApiError(409, 409);
        },
        { silent: true },
      );
    }, 15000);
    return () => {
      window.clearTimeout(expiry);
      window.clearInterval(timer);
    };
  }, [cancel, view, run]);

  const openList = () => {
    cancel();
    setSearch("");
    void run(list());
  };
  const item = view.kind === "detail" ? view.item : undefined;
  const title =
    view.kind === "owned"
      ? "Owned items"
      : view.kind === "create"
        ? "Save memory"
        : view.kind === "edit"
          ? "Edit memory"
          : view.kind === "invite"
            ? "Share investigation"
            : item
              ? kinds[item.kind]
              : "Memory";
  return (
    <dialog
      ref={dialog}
      aria-labelledby="memory-heading"
      onCancel={(e) => {
        e.preventDefault();
        close();
      }}
      className="m-auto max-h-[90dvh] w-[min(40rem,95vw)] overflow-y-auto rounded-xl border border-border-primary bg-base p-0 text-text-primary shadow-2xl backdrop:bg-black/60"
    >
      <header className="sticky top-0 z-10 flex items-center justify-between gap-3 border-b border-border-subtle bg-surface px-5 py-4">
        <div>
          <div className="mb-1 flex items-center gap-2 text-xs text-text-secondary">
            <Glyph name="cluster" size={14} />
            {clusterId}
          </div>
          <h2
            tabIndex={-1}
            ref={heading}
            id="memory-heading"
            className="m-0 text-lg font-semibold tracking-tight outline-none"
          >
            {title}
          </h2>
        </div>
        <div className="flex items-center gap-2">
          {view.kind !== "list" && (
            <Button
              variant="ghost"
              size="sm"
              onClick={openList}
              disabled={busy}
            >
              All memory
            </Button>
          )}
          <button
            type="button"
            aria-label="Close memory"
            className={iconButton}
            onClick={close}
          >
            <Glyph name="close" />
          </button>
        </div>
      </header>
      <div className="space-y-4 p-5 text-sm" aria-busy={busy}>
        {error && (
          <p role="alert" className="m-0 text-warning">
            {error}
          </p>
        )}
        {busy && (
          <div role="status" className={caption}>
            Working…
          </div>
        )}
        {view.kind === "empty" && !busy && !error && (
          <div role="status">Reopen memory to check access.</div>
        )}
        {(view.kind === "list" || (view.kind === "empty" && !busy)) && (
          <div className="flex flex-wrap items-center justify-between gap-2">
            <Button
              size="sm"
              variant="secondary"
              disabled={busy}
              onClick={() =>
                void run(async (api) => ({
                  kind: "owned",
                  rows: await api.owned(),
                }))
              }
            >
              Owned items
            </Button>
            <Button
              size="sm"
              disabled={busy}
              onClick={() => {
                cancel();
                setView({ kind: "create" });
              }}
            >
              Save memory
            </Button>
          </div>
        )}
        {view.kind === "list" && (
          <>
            <form
              className="flex items-end gap-2"
              onSubmit={(event) => {
                event.preventDefault();
                void run(list(search.trim()));
              }}
            >
              <label className={`${caption} flex-1`}>
                Search memory
                <input
                  type="search"
                  className={field}
                  value={search}
                  onChange={(e) => setSearch(e.target.value)}
                  placeholder="Search by text"
                />
              </label>
              <Button type="submit" variant="secondary" disabled={busy}>
                Search
              </Button>
            </form>
            <div className="divide-y divide-border-subtle rounded-lg border border-border-subtle bg-surface">
              {view.rows.map((row) => (
                <button
                  type="button"
                  key={row.id}
                  disabled={busy}
                  className="block w-full cursor-pointer rounded-lg px-4 py-3 text-left hover:bg-hover focus-visible:outline-2 focus-visible:outline-accent"
                  onClick={() =>
                    void run(async (api) =>
                      inspect(api, await api.read(row.id)),
                    )
                  }
                >
                  <span className="flex flex-wrap items-center justify-between gap-2 text-xs text-text-secondary">
                    <span className="font-medium text-accent">
                      {kinds[row.kind]}
                    </span>
                    <span>
                      {row.ownerId === actor ? "You" : row.ownerId} · Rev{" "}
                      {row.revision}
                    </span>
                  </span>
                  <span className="mt-1 block truncate">
                    {row.content.slice(0, 80)}
                  </span>
                </button>
              ))}
              {!view.rows.length && (
                <div className="p-5 text-center text-text-muted">
                  No accessible items on this page.
                </div>
              )}
            </div>
            {view.query ? (
              <div className="flex items-center justify-between gap-2">
                <Button
                  variant="secondary"
                  size="sm"
                  disabled={busy || !view.page}
                  onClick={() => void run(list(view.query, view.page - 1))}
                >
                  Previous
                </Button>
                <span className={caption}>Page {view.page + 1}</span>
                <Button
                  variant="secondary"
                  size="sm"
                  disabled={busy || view.page === 65535}
                  onClick={() => void run(list(view.query, view.page + 1))}
                >
                  Next
                </Button>
              </div>
            ) : (
              <p className={caption}>
                Showing accessible items from the first 50 candidates. Search to
                check more pages.
              </p>
            )}
          </>
        )}
        {view.kind === "owned" && (
          <>
            <p className="m-0 text-text-secondary">
              Remove your items here even after losing access to a source.
            </p>
            {view.rows.map((row) => (
              <div
                key={row.id}
                className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-border-subtle bg-surface p-3"
              >
                <code className="wrap-anywhere text-xs">
                  {row.id} · Rev {row.revision}
                </code>
                <Button
                  variant="secondary"
                  size="sm"
                  disabled={busy}
                  onClick={() => setRemoving(row)}
                >
                  {row.investigationId ? "Revoke access" : "Forget"}
                </Button>
              </div>
            ))}
            {!view.rows.length ? (
              <p>No owned items on this page.</p>
            ) : (
              <Button
                variant="secondary"
                size="sm"
                disabled={busy}
                onClick={() =>
                  void run(async (api) => ({
                    kind: "owned",
                    rows: await api.owned(view.rows.at(-1)?.id),
                  }))
                }
              >
                Next owned items
              </Button>
            )}
          </>
        )}
        {(view.kind === "create" ||
          view.kind === "edit" ||
          view.kind === "invite") && (
          <MemoryEditor
            item={view.kind === "edit" ? view.item : undefined}
            thread={thread}
            invite={view.kind === "invite"}
            busy={busy}
            save={(input, retryKey) =>
              void run(
                async (api) =>
                  inspect(
                    api,
                    await api.save(
                      input,
                      view.kind === "edit" ? view.item : undefined,
                      retryKey,
                    ),
                  ),
                { keepDraft: view.kind !== "edit" },
              )
            }
          />
        )}
        {item && view.kind === "detail" && (
          <>
            <section className="space-y-3">
              <div className="whitespace-pre-wrap wrap-anywhere rounded-lg border border-border-subtle bg-surface p-4 leading-relaxed">
                {item.content}
              </div>
              <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 text-xs text-text-secondary">
                <dt>Owner</dt>
                <dd className="m-0 wrap-anywhere">
                  {item.ownerId} · Revision {item.revision}
                </dd>
                <dt>Audience</dt>
                <dd className="m-0 whitespace-pre-wrap wrap-anywhere">
                  {[
                    ...(item.audience.users ?? []).map((u) => `Account · ${u}`),
                    ...(item.audience.groups ?? []).map((g) => `Group · ${g}`),
                  ].join("\n") || "Private"}
                </dd>
                <dt>Observed</dt>
                <dd className="m-0">
                  {new Date(item.observedAt).toLocaleString()}
                </dd>
                <dt>Expires</dt>
                <dd className="m-0">
                  {new Date(item.expiresAt).toLocaleString()}
                </dd>
                <dt>Item ID</dt>
                <dd className="m-0 wrap-anywhere font-mono">{item.id}</dd>
                {!!item.sourceIds?.length && (
                  <>
                    <dt>Sources</dt>
                    <dd className="m-0 wrap-anywhere font-mono">
                      {item.sourceIds.join(", ")}
                    </dd>
                  </>
                )}
              </dl>
              <div className="flex flex-wrap items-center gap-2 pt-2">
                {onUse && (
                  <Button
                    size="sm"
                    disabled={busy}
                    onClick={() =>
                      void run(async (api) => {
                        const checked = await api.read(item.id);
                        if (checked.revision !== item.revision)
                          throw new ApiError(409, 409);
                        close();
                        onUse(checked.id);
                      })
                    }
                  >
                    Use in temporary chat
                  </Button>
                )}
                <Button
                  size="sm"
                  variant="secondary"
                  disabled={busy}
                  onClick={() =>
                    void run(async (api) => {
                      const exported = await api.read(item.id, true);
                      if (exported.revision !== item.revision)
                        throw new ApiError(409, 409);
                      download(
                        `memory-${item.id}.json`,
                        JSON.stringify(exported, null, 2),
                      );
                    })
                  }
                >
                  Export
                </Button>
                {item.ownerId === actor && (
                  <>
                    <Button
                      size="sm"
                      variant="secondary"
                      disabled={busy}
                      onClick={() =>
                        void run(async (api) => {
                          const fresh = await api.read(item.id);
                          if (fresh.revision !== item.revision)
                            throw new ApiError(409, 409);
                          return { kind: "edit", item: fresh };
                        })
                      }
                    >
                      Edit
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={busy}
                      onClick={() =>
                        setRemoving({
                          id: item.id,
                          revision: item.revision,
                          investigationId:
                            item.kind === "share"
                              ? item.sourceIds?.[0]
                              : undefined,
                        })
                      }
                    >
                      {item.kind === "share" ? "Revoke access" : "Forget"}
                    </Button>
                  </>
                )}
              </div>
            </section>
            {view.timeline && (
              <InvestigationTeam
                key={item.revision}
                timeline={view.timeline}
                busy={busy}
                comment={(content) =>
                  void run(async (api) => {
                    const timeline = await api.team(
                      item,
                      "annotations",
                      content,
                    );
                    return { kind: "detail", item: timeline.share, timeline };
                  })
                }
                report={(save) =>
                  void run(async (api) => {
                    const timeline = await api.team(item, "exports");
                    if (save) {
                      if (timeline.report !== view.timeline?.report)
                        throw new ApiError(409, 409);
                      download(
                        `incident-${item.id}.txt`,
                        timeline.report ?? "",
                      );
                    }
                    return { kind: "detail", item: timeline.share, timeline };
                  })
                }
              />
            )}
          </>
        )}
        {removing && (
          <section className="grid gap-3 rounded-lg border border-border-primary bg-surface p-4">
            <p
              ref={confirm}
              tabIndex={-1}
              className="m-0 scroll-mt-24 wrap-anywhere"
            >
              Remove {removing.id} for everyone? Existing downloads will remain.
            </p>
            <div className="flex gap-2">
              <Button
                variant="danger"
                size="sm"
                disabled={busy}
                onClick={() =>
                  void run(async (api) => {
                    await api.remove(removing);
                    setSearch("");
                    return list()(api);
                  })
                }
              >
                {removing.investigationId
                  ? "Confirm revocation"
                  : "Confirm forget"}
              </Button>
              <Button
                variant="ghost"
                size="sm"
                onClick={() => setRemoving(undefined)}
              >
                Cancel
              </Button>
            </div>
          </section>
        )}
      </div>
    </dialog>
  );
}
