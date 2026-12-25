import { useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { validThread } from "@/lib/ai-api.ts";
import { uuidv4 } from "@/lib/uuid.ts";
import { caption, field } from "./InvestigationTeam.tsx";
import { type Entry, kinds, type Memory } from "./knowledge.ts";

// Directory-backed group names can contain commas. Keep one principal per
// line so editing an existing audience cannot grant access to fragments.
function names(value: string, separator = "\n") {
  return [
    ...new Set(
      value
        .split(separator)
        .map((s) => s.trim())
        .filter(Boolean),
    ),
  ];
}

export function MemoryEditor({
  item,
  thread,
  invite,
  busy,
  save,
}: {
  item?: Memory;
  thread?: string;
  invite: boolean;
  busy: boolean;
  save: (input: Entry, key?: string) => void;
}) {
  const [kind, setKind] = useState<Entry["kind"]>(
    item?.kind ?? (invite ? "share" : "preference"),
  );
  const [content, setContent] = useState(item?.content ?? "");
  const [users, setUsers] = useState(item?.audience.users?.join("\n") ?? "");
  const [groups, setGroups] = useState(item?.audience.groups?.join("\n") ?? "");
  const [sources, setSources] = useState(thread ?? "");
  const pending = useRef<{ body: string; key: string } | null>(null);
  const share = kind === "share";
  const preference = kind === "preference";
  const audience = preference
    ? {}
    : { users: names(users), groups: names(groups) };
  const count = (audience.users?.length ?? 0) + (audience.groups?.length ?? 0);
  const sourceIds = preference
    ? []
    : item
      ? (item.sourceIds ?? [])
      : names(sources, ",");
  const invalid =
    new TextEncoder().encode(content).length > 8192
      ? "Shorten your text to 8 KiB."
      : count > 32
        ? "Use up to 32 accounts and groups."
        : share && !count
          ? "Add an account or group to invite."
          : sourceIds.length > 8 || !sourceIds.every(validThread)
            ? "Use up to eight investigation IDs."
            : kind === "fact" && !sourceIds.length
              ? "Add an investigation to support this fact."
              : "";
  return (
    <form
      className="space-y-4"
      onSubmit={(event) => {
        event.preventDefault();
        if (invalid || busy || !content.trim()) return;
        const input = { kind, content, audience, sourceIds };
        if (item) {
          save(input);
          return;
        }
        // A transport failure may mean the write committed but its reply was lost.
        // Preserve one operation identifier for every retry of this payload.
        const body = JSON.stringify(input);
        if (pending.current?.body !== body)
          pending.current = {
            body,
            key: `${Date.now()}.${uuidv4()}`,
          };
        save(input, pending.current.key);
      }}
    >
      <fieldset className="m-0 grid min-w-0 gap-4 border-0 p-0" disabled={busy}>
        {!item && !share && (
          <label className={caption}>
            Kind
            <select
              className={field}
              value={kind}
              onChange={(e) => {
                setKind(e.target.value as Entry["kind"]);
                // Never carry private instructions into a shareable draft.
                setContent("");
                setGroups("");
                setUsers("");
              }}
            >
              {(["preference", "runbook", "fact"] as const).map((k) => (
                <option key={k} value={k}>
                  {kinds[k]}
                </option>
              ))}
            </select>
          </label>
        )}
        <div className="rounded-lg bg-accent-dim px-3 py-2 text-sm text-text-secondary">
          {share
            ? "Only the reviewed summary, evidence references and comments are shared. The transcript and approvals stay private."
            : preference
              ? "Personal instructions are private. They apply only when selected and cannot override policy."
              : "List every investigation used. Readers must have access to all sources. Keep secrets and private instructions out of saved text."}
        </div>
        {share && (
          <div className={caption}>
            Investigation <code className="wrap-anywhere">{sourceIds[0]}</code>
          </div>
        )}
        {!preference && !share && !item && (
          <label className={caption}>
            Investigation IDs (comma separated)
            <input
              className={field}
              value={sources}
              onChange={(e) => setSources(e.target.value)}
              placeholder={
                kind === "fact"
                  ? "Required for facts"
                  : "Optional for original guidance"
              }
            />
          </label>
        )}
        <label className={caption}>
          {share ? "Reviewed summary" : "Content"}
          <textarea
            className={field}
            rows={5}
            value={content}
            onChange={(e) => setContent(e.target.value)}
            placeholder={
              share
                ? "Describe the findings you want to share."
                : preference
                  ? "Example: Use concise tables for comparisons."
                  : "Write the fact or procedure."
            }
            required
          />
        </label>
        {!preference && (
          <section className="grid gap-2 border-t border-border-subtle pt-4">
            <h3 className="m-0 text-sm font-semibold">Audience</h3>
            <p className="m-0 text-xs text-text-secondary">
              Enter one account or group per line.
              {!share && " Leave both blank for private use."}
            </p>
            <div className="mt-1 grid gap-3 sm:grid-cols-2">
              <label className={caption}>
                Account IDs
                <textarea
                  rows={2}
                  className={field}
                  value={users}
                  onChange={(e) => setUsers(e.target.value)}
                />
              </label>
              <label className={caption}>
                Groups
                <textarea
                  rows={2}
                  className={field}
                  value={groups}
                  onChange={(e) => setGroups(e.target.value)}
                  placeholder="Kubernetes groups"
                />
              </label>
            </div>
          </section>
        )}
        {share && item && (
          <p className="text-sm text-warning">
            Saving changes clears all comments on this share.
          </p>
        )}
        {invalid && (
          <p role="status" className="text-xs text-text-secondary">
            {invalid}
          </p>
        )}
        <div className="flex flex-wrap items-center justify-between gap-3 border-t border-border-subtle pt-4">
          <span className="text-xs text-text-muted">
            {item ? `Editing revision ${item.revision}` : "Saved for 90 days"}
          </span>
          <Button type="submit" disabled={!!invalid || !content.trim()}>
            {item ? "Save changes" : share ? "Send invitation" : "Save item"}
          </Button>
        </div>
      </fieldset>
    </form>
  );
}
