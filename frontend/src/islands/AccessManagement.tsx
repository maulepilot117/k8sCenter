import { useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ApiError, api, goToPasskeyEnrollment } from "@/lib/api.ts";
import { logout } from "@/lib/auth.ts";
import type { UserInfo } from "@/lib/k8s-types.ts";
import {
  failure,
  loadWorkloads,
  type Resource,
  resize,
  resources,
  type Scope,
  type Target,
  type Workload,
} from "@/lib/managed-access.ts";
import { WIZARD_INPUT_CLASS } from "@/lib/wizard-constants.ts";
import AccessEditor from "./AccessEditor.tsx";
import AccountPasskeys from "./AccountPasskeys.tsx";

export default function AccessManagement() {
  const [user, setUser] = useState<UserInfo>();
  const [error, setError] = useState("");
  const [page, setPage] = useState("Workloads");
  useEffect(() => {
    const ctrl = new AbortController();
    const signout = new BroadcastChannel("kc:sign-out");
    signout.onmessage = () => {
      ctrl.abort();
      setUser(undefined);
      globalThis.location.replace("/login");
    };
    api<{ user: UserInfo; managedAccess?: boolean; scope?: string }>(
      "/v1/auth/me",
      { signal: ctrl.signal },
    )
      .then(({ data }) => {
        if (ctrl.signal.aborted) return;
        if (data.scope === "enroll") {
          goToPasskeyEnrollment();
          return;
        }
        if (!data.managedAccess) {
          globalThis.location.replace("/");
          return;
        }
        setUser(data.user);
      })
      .catch((e) => {
        if (!ctrl.signal.aborted) setError(failure(e));
      });
    return () => {
      ctrl.abort();
      signout.close();
    };
  }, []);
  const admin = user?.roles?.includes("admin") === true;
  return (
    <main className="min-h-dvh bg-base text-text-primary text-sm">
      <header className="border-b border-border-subtle bg-surface">
        <div className="mx-auto flex max-w-6xl items-center gap-4 px-5 py-3">
          <strong className="mr-auto text-base">k8sCenter</strong>
          {user?.username}
          <Button
            variant="secondary"
            size="sm"
            onClick={async () => {
              setUser(undefined);
              await logout();
              globalThis.location.replace("/login");
            }}
          >
            Sign out
          </Button>
        </div>
      </header>
      <div className="mx-auto max-w-6xl space-y-6 px-5 py-7">
        <h1 className="text-2xl font-semibold">Managed access</h1>
        {error ? (
          <p role="alert">
            {error}{" "}
            <a className="underline" href="/login">
              Sign in
            </a>
          </p>
        ) : !user ? (
          <p role="status">Verifying your account…</p>
        ) : (
          <>
            <nav aria-label="Managed access" className="flex flex-wrap gap-2">
              {[
                "Workloads",
                ...(admin
                  ? ["Assignments", "Directory", "Targets", "History"]
                  : []),
                "Account",
              ].map((name) => (
                <Button
                  key={name}
                  aria-current={name === page ? "page" : undefined}
                  variant={name === page ? "primary" : "secondary"}
                  onClick={() => setPage(name)}
                >
                  {name}
                </Button>
              ))}
            </nav>
            {page === "Workloads" ? (
              <Workloads />
            ) : page === "Account" ? (
              user.provider === "local" ? (
                <AccountPasskeys />
              ) : (
                <p>
                  Manage your sign-in methods through your{" "}
                  {user.provider === "ldap"
                    ? "LDAP directory"
                    : user.provider === "oidc"
                      ? "OIDC provider"
                      : "identity provider"}
                  .
                </p>
              )
            ) : admin ? (
              <AccessEditor key={page} page={page} />
            ) : null}
          </>
        )}
      </div>
    </main>
  );
}

const key = (t: Target) => JSON.stringify([t.id, t.generation, t.revision]);

function Workloads() {
  const [targets, setTargets] = useState<Target[]>();
  const [error, setError] = useState("");
  const [active, setActive] = useState("");
  const [renew, setRenew] = useState(false);
  const [reload, setReload] = useState(() => new AbortController());
  useEffect(() => {
    if (renew) return;
    const ctrl = new AbortController();
    let timer: number;
    async function update() {
      try {
        const { data } = await api<Target[]>("/v1/access/targets", {
          signal: AbortSignal.any([ctrl.signal, reload.signal]),
        });
        if (ctrl.signal.aborted) return;
        setTargets(data);
        if (
          active &&
          !data.some((t) => key(t) === active && t.status === "ready")
        ) {
          setActive("");
          setError("Your assignment changed. Select a ready cluster again.");
        }
      } catch (e) {
        if (ctrl.signal.aborted) return;
        setTargets(undefined);
        setActive("");
        setError(failure(e));
        if (
          e instanceof ApiError &&
          e.reason === "membership_renewal_required"
        ) {
          setRenew(true);
          return;
        }
      }
      if (!ctrl.signal.aborted) timer = window.setTimeout(update, 25000);
    }
    void update();
    return () => {
      ctrl.abort();
      window.clearTimeout(timer);
    };
  }, [reload, active, renew]);
  const selected = targets?.find(
    (t) => key(t) === active && t.status === "ready",
  );
  return (
    <section className="space-y-4">
      <div className="flex items-center justify-between">
        <h2 className="text-lg font-medium">Assigned clusters</h2>
        <Button
          variant="secondary"
          size="sm"
          disabled={renew}
          onClick={() => {
            setError("");
            setTargets(undefined);
            setActive("");
            reload.abort();
            setReload(new AbortController());
          }}
        >
          Refresh assignments
        </Button>
      </div>
      {error && <p role="alert">{error}</p>}
      {renew && (
        <Button
          onClick={async () => {
            await logout();
            globalThis.location.replace("/login");
          }}
        >
          Sign in again
        </Button>
      )}
      {!targets && !error && <p role="status">Checking assignments…</p>}
      {targets?.length === 0 && (
        <p className="rounded-lg border border-border-subtle p-5">
          No clusters assigned. Ask an administrator for a namespace role.
        </p>
      )}
      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
        {targets?.map((t) => (
          <button
            type="button"
            key={key(t)}
            disabled={t.status !== "ready"}
            aria-pressed={key(t) === active}
            onClick={() => {
              setError("");
              setActive(key(t));
            }}
            className="rounded-lg border border-border-subtle bg-surface p-4 text-left hover:border-brand aria-pressed:border-brand disabled:opacity-60"
          >
            <span className="block break-all font-medium">{t.id}</span>
            <span className="mt-1 block text-xs text-text-secondary">
              {t.status} · {t.namespaces.length} namespaces · revision{" "}
              {t.revision}
            </span>
          </button>
        ))}
      </div>
      {selected && <Namespace key={active} target={selected} />}
    </section>
  );
}

function Namespace({ target }: { target: Target }) {
  const [namespace, setNamespace] = useState("");
  const [kind, setKind] = useState<Resource>("pods");
  const [reload, setReload] = useState(0);
  return (
    <>
      <div className="grid gap-4 sm:grid-cols-2">
        <label>
          Namespace
          <select
            className={WIZARD_INPUT_CLASS}
            value={namespace}
            onChange={(e) => setNamespace(e.target.value)}
          >
            <option value="">Select a namespace</option>
            {target.namespaces.map((ns) => (
              <option key={ns}>{ns}</option>
            ))}
          </select>
        </label>
        <label>
          Resource
          <select
            className={WIZARD_INPUT_CLASS}
            value={kind}
            onChange={(e) => setKind(e.target.value as Resource)}
          >
            {resources.map((k) => (
              <option key={k}>{k}</option>
            ))}
          </select>
        </label>
      </div>
      {namespace && target.namespaces.includes(namespace) && (
        <Resources
          key={[namespace, kind, reload].join("/")}
          target={target}
          namespace={namespace}
          kind={kind}
          refresh={() => setReload((r) => r + 1)}
        />
      )}
    </>
  );
}

function Resources({
  target,
  namespace,
  kind,
  refresh,
}: Scope & { refresh: () => void }) {
  const [scope] = useState<Scope>({ target, namespace, kind });
  const [result, setResult] =
    useState<Awaited<ReturnType<typeof loadWorkloads>>>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [selected, setSelected] = useState<Workload>();
  const [ctrl] = useState(() => new AbortController());
  useEffect(() => {
    loadWorkloads(scope, ctrl.signal)
      .then((data) => {
        if (!ctrl.signal.aborted) setResult(data);
      })
      .catch((e) => {
        if (!ctrl.signal.aborted) setError(failure(e));
      });
    return () => ctrl.abort();
  }, [scope, ctrl]);
  return (
    <div className="space-y-3">
      <div className="flex items-center justify-between">
        <h3 className="font-medium">
          {namespace} / {kind}
        </h3>
        <Button size="sm" variant="secondary" disabled={busy} onClick={refresh}>
          Refresh list
        </Button>
      </div>
      {error ? (
        <p role="alert">{error}</p>
      ) : !result ? (
        <p role="status">Checking permissions…</p>
      ) : result.items.length === 0 ? (
        <p>No {kind} in this namespace.</p>
      ) : (
        <div className="overflow-x-auto rounded-lg border border-border-subtle">
          <table className="w-full text-left">
            <thead className="bg-surface text-text-secondary">
              <tr>
                <th className="p-3">Name</th>
                <th className="p-3">Status</th>
                {result.scale && <th className="p-3">Replicas</th>}
              </tr>
            </thead>
            <tbody>
              {result.items.map((row) => (
                <tr
                  key={row.metadata.uid}
                  className="border-t border-border-subtle"
                >
                  <td className="p-3">{row.metadata.name}</td>
                  <td className="p-3">
                    {row.status?.phase ??
                      (row.spec?.replicas != null
                        ? (row.status?.readyReplicas ?? 0) + " ready"
                        : (row.status?.numberReady ?? "—"))}
                  </td>
                  {result.scale && (
                    <td className="p-3">
                      <Button
                        size="sm"
                        disabled={busy}
                        variant="secondary"
                        onClick={() => setSelected(row)}
                      >
                        Scale from {row.spec?.replicas}
                      </Button>
                    </td>
                  )}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {selected && (
        <form
          key={selected.metadata.uid}
          className="flex flex-wrap items-end gap-3 rounded-lg bg-surface p-4"
          onSubmit={async (e) => {
            e.preventDefault();
            const count = Number(new FormData(e.currentTarget).get("replicas"));
            setBusy(true);
            try {
              await resize(scope, selected, count, ctrl.signal);
              if (!ctrl.signal.aborted) refresh();
            } catch (e) {
              setError(failure(e));
              setResult(undefined);
              setSelected(undefined);
            } finally {
              setBusy(false);
            }
          }}
        >
          <label>
            Replicas for {target.id} / {namespace} / {selected.metadata.name}
            <input
              className={WIZARD_INPUT_CLASS}
              type="number"
              min="0"
              max="2147483647"
              name="replicas"
              required
              defaultValue={selected.spec?.replicas}
            />
          </label>
          <Button type="submit" loading={busy}>
            Apply scale
          </Button>
          <Button
            disabled={busy}
            variant="secondary"
            onClick={() => setSelected(undefined)}
          >
            Cancel
          </Button>
        </form>
      )}
    </div>
  );
}
