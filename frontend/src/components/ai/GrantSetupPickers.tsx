import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ApiError, apiGet } from "@/lib/api.ts";
import type { LocalUser } from "@/lib/user-types.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";

const label = "block text-sm font-medium text-text-secondary";
const list =
  "max-h-52 overflow-y-auto space-y-1 rounded-lg border border-border-subtle p-3";
const choice = "flex items-center gap-2 break-all text-sm";
const validSegment = (s: string) =>
  typeof s === "string" && /^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?$/.test(s);
export function toggleSelection(items: string[], value: string) {
  return items.includes(value)
    ? items.filter((x) => x !== value)
    : [...items, value];
}

type Account = LocalUser & { displayName?: string };
type Resource = {
  metadata: {
    name: string;
    namespace?: string;
    uid?: string;
    deletionTimestamp?: string;
  };
  spec?: { containers?: unknown[] };
};
type Kind = "deployments" | "pods";
export function targetLabel(pin: string) {
  const [, , kind, ns, name] = pin.split("/");
  return `${kind === "pods" ? "Pod" : kind === "deployments" ? "Deployment" : kind} ${ns}/${name}`;
}
function pin(item: Resource, kind: Kind, namespace: string) {
  const m = item?.metadata;
  if (
    !m ||
    m.namespace !== namespace ||
    !validSegment(namespace) ||
    !validSegment(m.name) ||
    !m.uid ||
    !validSegment(m.uid) ||
    m.uid === "absent" ||
    m.deletionTimestamp
  )
    return "";
  return [
    kind === "pods" ? "core" : "apps",
    "v1",
    kind,
    namespace,
    m.name,
    m.uid,
  ].join("/");
}

// Read one authorized page at a time. Searches cover loaded records only.
// Remount the list for a new namespace, kind or registration.
function usePage<T>(clusterId: string, path: string, enabled: boolean) {
  const [items, setItems] = useState<T[]>([]);
  const [more, setMore] = useState("");
  const [partial, setPartial] = useState(false);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const [page, setPage] = useState({ cursor: "" });
  useEffect(() => {
    if (!enabled) return;
    const controller = new AbortController();
    const { signal } = controller;
    setLoading(true);
    setError("");
    const params = new URLSearchParams({ limit: "100" });
    if (page.cursor) params.set("continue", page.cursor);
    const url = path === "/v1/users" ? path : `${path}?${params}`;
    apiGet<T[]>(url, { clusterId, signal })
      .then(({ data, metadata }) => {
        if (signal.aborted) return;
        if (metadata?.accessDenied) {
          setError("Access denied. Check list permissions.");
          return;
        }
        const records = data ?? [];
        if (!Array.isArray(records)) throw new Error("Invalid list");
        setItems((old) => (page.cursor ? [...old, ...records] : records));
        setMore(metadata?.continue ?? "");
        setPartial(!!metadata?.truncated);
      })
      .catch((e) => {
        if (!signal.aborted)
          setError(
            e instanceof ApiError && e.status === 403
              ? "Access denied. Check list permissions."
              : "Unable to read this list.",
          );
      })
      .finally(() => {
        if (!signal.aborted) setLoading(false);
      });
    return () => controller.abort();
  }, [clusterId, path, page, enabled]);
  const status = enabled && (
    <div className="flex flex-wrap gap-2 items-center text-sm" role="status">
      {loading ? (
        "Loading…"
      ) : error ? (
        <>
          {error}
          <Button
            size="sm"
            variant="secondary"
            onClick={() => setPage({ ...page })}
          >
            Retry
          </Button>
        </>
      ) : (
        <>
          {(partial || more) && "Partial list. Search covers loaded entries."}
          {more && (
            <Button
              size="sm"
              variant="secondary"
              onClick={() => setPage({ cursor: more })}
            >
              Load more
            </Button>
          )}
        </>
      )}
    </div>
  );
  return { items, status, ready: !loading && !error };
}

export interface Audience {
  actorIds: string[];
  groups: string[];
}
export function GrantAudience({
  clusterId,
  self,
  selection,
  onChange,
}: {
  clusterId: string;
  self: { id: string; username: string; kubernetesGroups?: string[] };
  selection: Audience;
  onChange: (audience: Audience) => void;
}) {
  const [custom, setCustom] = useState(
    selection.actorIds.length !== 1 ||
      selection.actorIds[0] !== self.id ||
      selection.groups.length > 0,
  );
  const [search, setSearch] = useState("");
  const [manual, setManual] = useState("");
  const [type, setType] = useState<keyof Audience>("actorIds");
  const users = usePage<Account>(clusterId, "/v1/users", custom);
  const names = new Map(
    users.items.map((u) => [
      u.id,
      [u.displayName, u.username, u.k8sUsername].filter(Boolean).join(" · "),
    ]),
  );
  names.set(self.id, `${self.username} (me)`);
  const groups = [
    ...new Set([
      ...(self.kubernetesGroups ?? []),
      ...users.items.flatMap((u) => u.k8sGroups ?? []),
    ]),
  ];
  const entries = (key: keyof Audience, values: string[]) =>
    [...new Set([...selection[key], ...values])]
      .filter((id) => !!id)
      .map((id) => ({
        id,
        name: key === "groups" ? id : (names.get(id) ?? id),
      }))
      .filter(({ name }) =>
        name.toLowerCase().includes(search.trim().toLowerCase()),
      );
  const people = entries("actorIds", [...names.keys()]);
  const teams = entries("groups", groups);
  function choices(key: keyof Audience, records: typeof people) {
    return records.map(({ id, name }) => (
      <label className={choice} key={id}>
        <input
          type="checkbox"
          checked={selection[key].includes(id)}
          onChange={() =>
            onChange({
              ...selection,
              [key]: toggleSelection(selection[key], id),
            })
          }
        />
        {name}
      </label>
    ));
  }
  return (
    <fieldset className="space-y-2">
      <legend className="font-medium">Who can use this grant?</legend>
      <div className="flex flex-wrap gap-2">
        <Button
          size="sm"
          variant={custom ? "secondary" : "primary"}
          aria-pressed={!custom}
          onClick={() => {
            setCustom(false);
            onChange({ actorIds: [self.id], groups: [] });
          }}
        >
          Only me
        </Button>
        <Button
          size="sm"
          variant={custom ? "primary" : "secondary"}
          aria-pressed={custom}
          onClick={() => {
            if (!custom) {
              setCustom(true);
              onChange({ actorIds: [], groups: [] });
            }
          }}
        >
          Choose people and groups
        </Button>
      </div>
      {custom && (
        <>
          <p className={label}>
            When both lists are set, each person must be selected and belong to
            a selected Kubernetes group.
          </p>
          <label className={label}>
            Search people and groups
            <input
              type="search"
              className={FORM_CONTROL_CLASS}
              value={search}
              onChange={(e) => setSearch(e.target.value)}
            />
          </label>
          {users.status}
          <div className={list}>
            <strong className={label}>Accounts</strong>
            {choices("actorIds", people)}
            <strong className={label}>Kubernetes groups</strong>
            {choices("groups", teams)}
            {users.ready && !people.length && !teams.length && "No matches."}
          </div>
          <details>
            <summary className="cursor-pointer text-sm">
              Add an external identity
            </summary>
            <div className="flex flex-wrap items-end gap-2">
              <label className={label}>
                Identity type
                <select
                  className={FORM_CONTROL_CLASS}
                  value={type}
                  onChange={(e) =>
                    setType(e.target.value === "groups" ? "groups" : "actorIds")
                  }
                >
                  <option value="actorIds">Account ID</option>
                  <option value="groups">Kubernetes group</option>
                </select>
              </label>
              <label className={label}>
                Exact value
                <input
                  className={FORM_CONTROL_CLASS}
                  value={manual}
                  onChange={(e) => setManual(e.target.value)}
                />
              </label>
              <Button
                variant="secondary"
                disabled={
                  !manual.trim() ||
                  manual.trim() !== manual ||
                  selection[type].includes(manual)
                }
                onClick={() => {
                  onChange({
                    ...selection,
                    [type]: [...selection[type], manual],
                  });
                  setManual("");
                  setSearch("");
                }}
              >
                Add identity
              </Button>
            </div>
          </details>
        </>
      )}
    </fieldset>
  );
}

interface TargetProps {
  clusterId: string;
  kind: Kind;
  selected: string[];
  onChange: (targets: string[]) => void;
  allowedNamespaces?: string[] | null;
}
export function GrantTargets(props: TargetProps) {
  const [browse, setBrowse] = useState(false);
  const [search, setSearch] = useState("");
  const [namespace, setNamespace] = useState("");
  const namespaces = usePage<Resource>(
    props.clusterId,
    "/v1/resources/namespaces",
    browse,
  );
  const names = [
    ...new Set(
      namespaces.items
        .map((r) => r?.metadata?.name)
        .filter(
          (name) =>
            validSegment(name) &&
            (!props.allowedNamespaces ||
              props.allowedNamespaces.includes(name)) &&
            name.includes(search.trim().toLowerCase()),
        ),
    ),
  ];
  return (
    <fieldset className="space-y-2">
      <legend className="font-medium">
        Resources · {props.selected.length} of 32 selected
      </legend>
      {props.selected.map((item) => (
        <div className="flex items-center gap-2 break-all text-sm" key={item}>
          {targetLabel(item)}
          <Button
            size="sm"
            variant="ghost"
            aria-label={`Remove ${targetLabel(item)}`}
            onClick={() =>
              props.onChange(toggleSelection(props.selected, item))
            }
          >
            Remove
          </Button>
        </div>
      ))}
      {!browse ? (
        <Button variant="secondary" size="sm" onClick={() => setBrowse(true)}>
          Browse namespaces
        </Button>
      ) : (
        <>
          {namespaces.status}
          <div className="grid grid-cols-1 gap-2 md:grid-cols-2">
            <label className={label}>
              Search namespaces
              <input
                className={FORM_CONTROL_CLASS}
                type="search"
                value={search}
                onChange={(e) => {
                  setSearch(e.target.value);
                  setNamespace("");
                }}
              />
            </label>
            <label className={label}>
              Namespace
              <select
                className={FORM_CONTROL_CLASS}
                value={namespace}
                onChange={(e) => setNamespace(e.target.value)}
              >
                <option value="">Choose a namespace</option>
                {names.map((ns) => (
                  <option key={ns} value={ns}>
                    {ns}
                  </option>
                ))}
              </select>
            </label>
          </div>
          {!names.length && namespaces.ready && (
            <p className={label}>No matching namespaces.</p>
          )}
          {namespace && (
            <Resources key={namespace} namespace={namespace} {...props} />
          )}
        </>
      )}
    </fieldset>
  );
}
function Resources({
  clusterId,
  kind,
  selected,
  onChange,
  namespace,
}: TargetProps & { namespace: string }) {
  const [search, setSearch] = useState("");
  const resources = usePage<Resource>(
    clusterId,
    `/v1/resources/${kind}/${namespace}`,
    true,
  );
  const filtered = resources.items.filter((r) =>
    r?.metadata?.name?.includes(search.trim().toLowerCase()),
  );
  const rows = new Map(
    filtered.map((item) => [pin(item, kind, namespace), item]),
  );
  rows.delete("");
  return (
    <>
      <label className={label}>
        Search resources
        <input
          className={FORM_CONTROL_CLASS}
          type="search"
          value={search}
          onChange={(e) => setSearch(e.target.value)}
        />
      </label>
      {resources.status}
      {!rows.size && resources.ready && (
        <p className={label}>No matching live resources.</p>
      )}
      {!!rows.size && (
        <div className={list}>
          {Array.from(rows, ([value, item]) => {
            const checked = selected.includes(value);
            const multi =
              kind === "pods" && item.spec?.containers?.length !== 1;
            return (
              <label key={value} className={choice}>
                <input
                  type="checkbox"
                  checked={checked}
                  disabled={
                    !checked &&
                    (multi ||
                      selected.length >= 32 ||
                      selected.some(
                        (s) => targetLabel(s) === targetLabel(value),
                      ))
                  }
                  onChange={() => onChange(toggleSelection(selected, value))}
                />
                {targetLabel(value)}
                {multi && " · Choose a single-container Pod"}
              </label>
            );
          })}
        </div>
      )}
    </>
  );
}

// Check current object identity immediately before writing. Never substitute
// a new UID for a deleted or recreated object, even if its name is unchanged.
export async function stalePin(
  clusterId: string,
  targets: string[],
  signal: AbortSignal,
) {
  for (const target of targets) {
    const [, , kind, ns, name] = target.split("/");
    if (
      (kind !== "pods" && kind !== "deployments") ||
      !validSegment(ns) ||
      !validSegment(name)
    )
      return target;
    try {
      signal.throwIfAborted();
      const { data, metadata } = await apiGet<Resource>(
        `/v1/resources/${kind}/${ns}/${name}`,
        { signal, clusterId },
      );
      if (
        metadata?.accessDenied ||
        pin(data, kind, ns) !== target ||
        (kind === "pods" && data.spec?.containers?.length !== 1)
      )
        return target;
    } catch {
      return target;
    }
  }
}
