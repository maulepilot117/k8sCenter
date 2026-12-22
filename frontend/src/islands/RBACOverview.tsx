import { type ChangeEvent, Fragment, useEffect, useState } from "react";
import PageHeader from "@/components/ui/PageHeader.tsx";
import { SearchBar } from "@/components/ui/SearchBar.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import { apiGet } from "@/lib/api.ts";
import { RESOURCE_DETAIL_PATHS } from "@/lib/constants.ts";
import {
  computeEffectivePermissions,
  type EffectiveRule,
  type ResolvedBinding,
  resolveBindings,
  resolveRoleHref,
  roleMapKey,
  subjectKey,
} from "@/lib/rbac-utils.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";

interface Binding {
  metadata: { name: string; namespace?: string };
  roleRef: { kind: string; name: string; apiGroup: string };
  subjects?: Array<{ kind: string; name: string; namespace?: string }>;
}

interface Role {
  metadata: { name: string; namespace?: string };
  rules?: Array<{
    apiGroups?: string[];
    resources?: string[];
    verbs?: string[];
  }>;
}

function SubjectPermissions({
  name,
  rules,
}: {
  name: string;
  rules: EffectiveRule[];
}) {
  const th = "py-2 pr-6 text-left text-xs font-medium text-text-muted";
  return (
    <>
      <h2 className="m-0 text-sm font-medium text-text-primary">
        Permissions bound to {name}
      </h2>
      <p className="m-0 mt-1 mb-2 text-xs text-text-muted">
        From all of its own bindings. Rights it gets through a group are not
        included.
      </p>
      <table className="w-full text-xs">
        <thead>
          <tr className="border-b border-border-subtle">
            <th className={th}>Resources</th>
            <th className={th}>Verbs</th>
            <th className={th}>Source</th>
          </tr>
        </thead>
        <tbody className="divide-y divide-border-subtle">
          {rules.map((rule, i) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: rules have no id and the list is replaced whole, never reordered
            <tr key={i} className="align-top">
              <td className="py-2 pr-6 font-mono text-text-secondary">
                {rule.resources.join(", ")}
              </td>
              <td className="py-2 pr-6 text-text-secondary">
                {rule.verbs.join(", ")}
              </td>
              <td className="py-2 text-text-muted">{rule.source}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </>
  );
}

export default function RBACOverview() {
  const isClient = useIsClient();
  const [rows, setRows] = useState<ResolvedBinding[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [search, setSearch] = useState("");
  const [hideSystem, setHideSystem] = useState(true);
  // The open row, by index: a subject has one row per binding.
  const [openRow, setOpenRow] = useState<string | null>(null);
  const [truncated, setTruncated] = useState(false);

  // Store raw data for effective permissions computation
  const [rawBindings, setRawBindings] = useState<Binding[]>([]);
  const [roleMap, setRoleMap] = useState<Map<string, Role>>(new Map());

  useEffect(() => {
    if (!IS_BROWSER) return;

    async function fetchData() {
      try {
        const [rb, crb, roles, clusterRoles] = await Promise.all([
          apiGet<Binding[]>("/v1/resources/rolebindings?limit=500"),
          apiGet<Binding[]>("/v1/resources/clusterrolebindings?limit=500"),
          apiGet<Role[]>("/v1/resources/roles?limit=500"),
          apiGet<Role[]>("/v1/resources/clusterroles?limit=500"),
        ]);

        setTruncated(
          [rb, crb, roles, clusterRoles].some((r) => !!r.metadata?.continue),
        );

        const allBindings: Binding[] = [];
        if (Array.isArray(rb.data)) allBindings.push(...rb.data);
        if (Array.isArray(crb.data)) allBindings.push(...crb.data);
        setRawBindings(allBindings);

        // Build role lookup map using shared key scheme
        const rMap = new Map<string, Role>();
        if (Array.isArray(roles.data)) {
          for (const r of roles.data) {
            rMap.set(
              roleMapKey("Role", r.metadata.namespace, r.metadata.name),
              r,
            );
          }
        }
        if (Array.isArray(clusterRoles.data)) {
          for (const cr of clusterRoles.data) {
            rMap.set(
              roleMapKey("ClusterRole", undefined, cr.metadata.name),
              cr,
            );
          }
        }
        setRoleMap(rMap);

        setRows(resolveBindings(allBindings, rMap));
      } catch {
        setError("Failed to load RBAC data");
      }
      setLoading(false);
    }

    fetchData();
  }, []);

  if (!isClient) return null;

  const filtered = rows.filter((r) => {
    if (hideSystem && r.subjectName.startsWith("system:")) {
      return false;
    }
    if (search) {
      const q = search.toLowerCase();
      return (
        r.subjectName.toLowerCase().includes(q) ||
        r.roleName.toLowerCase().includes(q) ||
        r.bindingName.toLowerCase().includes(q)
      );
    }
    return true;
  });

  return (
    <div>
      <PageHeader
        title="RBAC overview"
        description="Who is bound to which role. Select a subject to see what its bindings grant."
      />

      {/* Filters */}
      <div className="mb-4 flex flex-wrap items-center gap-4">
        <div className="min-w-[200px] max-w-xs flex-1">
          <SearchBar
            value={search}
            onInput={setSearch}
            placeholder="Filter by subject, role, or binding…"
          />
        </div>
        <label className="flex items-center gap-2 text-sm text-text-secondary">
          <input
            type="checkbox"
            checked={hideSystem}
            onChange={(e: ChangeEvent<HTMLInputElement>) =>
              setHideSystem(e.currentTarget.checked)
            }
            className="rounded border-border-primary text-brand focus:ring-brand"
          />
          Hide system accounts
        </label>
        <span className="text-xs text-text-muted">
          {filtered.length} of {rows.length} entries
          {truncated &&
            " loaded. The cluster has more roles or bindings than this page reads."}
        </span>
      </div>

      {loading && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {error && <p className="text-sm text-danger py-4">{error}</p>}

      {!loading && !error && (
        <div className="overflow-x-auto rounded-lg border border-border-primary bg-surface">
          <table className="w-full min-w-[840px] table-fixed text-sm">
            <colgroup>
              <col className="w-[22%]" />
              <col className="w-[120px]" />
              <col />
              <col />
              <col className="w-[136px]" />
              <col className="w-[64px]" />
            </colgroup>
            <thead>
              <tr className="border-b border-border-primary bg-surface">
                <th className="px-3 py-2 text-left text-xs font-medium text-text-muted">
                  Subject
                </th>
                <th className="px-3 py-2 text-left text-xs font-medium text-text-muted">
                  Kind
                </th>
                <th className="px-3 py-2 text-left text-xs font-medium text-text-muted">
                  Binding
                </th>
                <th className="px-3 py-2 text-left text-xs font-medium text-text-muted">
                  Role
                </th>
                <th className="px-3 py-2 text-left text-xs font-medium text-text-muted">
                  Namespace
                </th>
                <th className="px-3 py-2 text-right text-xs font-medium text-text-muted">
                  Rules
                </th>
              </tr>
            </thead>
            <tbody className="divide-y divide-border-subtle">
              {filtered.map((r, i) => {
                const bindingPath =
                  RESOURCE_DETAIL_PATHS[
                    r.bindingKind === "ClusterRoleBinding"
                      ? "clusterrolebindings"
                      : "rolebindings"
                  ];
                const bindingHref = r.bindingNamespace
                  ? `${bindingPath}/${r.bindingNamespace}/${r.bindingName}`
                  : `${bindingPath}/${r.bindingName}`;

                const roleHref = resolveRoleHref(
                  r.roleKind,
                  r.roleName,
                  r.bindingNamespace,
                );

                const key = `${r.subjectName}-${r.bindingName}-${i}`;
                const isOpen = openRow === key;
                const toggle = () => setOpenRow(isOpen ? null : key);

                return (
                  <Fragment key={key}>
                    <tr
                      className={`cursor-pointer hover:bg-hover/30 ${
                        isOpen ? "bg-accent-dim" : ""
                      }`}
                      onClick={toggle}
                    >
                      <td className="px-3 py-2">
                        <button
                          type="button"
                          aria-expanded={isOpen}
                          className="cursor-pointer max-w-full text-left break-words font-mono text-[13px] text-text-primary"
                          onClick={(e) => {
                            e.stopPropagation();
                            toggle();
                          }}
                        >
                          {r.subjectName}
                        </button>
                        {r.subjectNamespace &&
                          r.subjectNamespace !== r.bindingNamespace && (
                            <div className="text-xs text-text-muted">
                              from namespace {r.subjectNamespace}
                            </div>
                          )}
                      </td>
                      <td className="px-3 py-2 text-text-secondary">
                        {r.subjectKind}
                      </td>
                      <td className="px-3 py-2">
                        <a
                          href={bindingHref}
                          className="break-words font-mono text-[13px] text-brand hover:underline"
                          onClick={(e) => e.stopPropagation()}
                        >
                          {r.bindingName}
                        </a>
                      </td>
                      <td className="px-3 py-2">
                        <a
                          href={roleHref}
                          className="break-words font-mono text-[13px] text-brand hover:underline"
                          onClick={(e) => e.stopPropagation()}
                        >
                          {r.roleName}
                        </a>
                      </td>
                      <td className="break-words px-3 py-2 text-text-secondary">
                        {r.bindingNamespace ?? "(cluster)"}
                      </td>
                      <td className="px-3 py-2 text-right font-mono text-xs tabular-nums text-text-secondary">
                        {r.rulesCount ?? "—"}
                      </td>
                    </tr>
                    {isOpen && (
                      <tr>
                        <td colSpan={6} className="bg-elevated px-3 py-4">
                          <SubjectPermissions
                            name={r.subjectName}
                            rules={computeEffectivePermissions(
                              subjectKey(
                                r.subjectKind,
                                r.subjectName,
                                r.subjectNamespace,
                              ),
                              rawBindings,
                              roleMap,
                            )}
                          />
                        </td>
                      </tr>
                    )}
                  </Fragment>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </div>
  );
}
