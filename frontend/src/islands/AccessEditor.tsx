import { type FormEvent, useEffect, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import { ApiError, api } from "@/lib/api.ts";
import {
  failure,
  type Inventory,
  inventory,
  type Review,
} from "@/lib/managed-access.ts";
import { WIZARD_INPUT_CLASS as field } from "@/lib/wizard-constants.ts";
import ManagedLocalAccount from "./ManagedLocalAccount.tsx";

const card = "space-y-3 rounded-lg border border-border-subtle bg-surface p-4";
const date = (value?: string) =>
  value ? new Date(value).toLocaleString() : "—";
const time = (form: FormData, key: string) =>
  form.get(key) ? new Date(String(form.get(key))).toISOString() : undefined;
type Edit = { name: string; change: Record<string, unknown> };

export default function AccessEditor({ page }: { page: string }) {
  const [data, setData] = useState<Inventory>();
  const [reload, setReload] = useState(() => new AbortController());
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  useEffect(() => {
    const ctrl = new AbortController();
    inventory(AbortSignal.any([ctrl.signal, reload.signal]), page === "Targets")
      .then((value) => {
        if (!ctrl.signal.aborted) setData(value);
      })
      .catch((e) => {
        if (!ctrl.signal.aborted) setError(failure(e));
      });
    return () => ctrl.abort();
  }, [reload, page]);
  function refresh(message = "") {
    setError("");
    setNotice(message);
    setData(undefined);
    reload.abort();
    setReload(new AbortController());
  }
  return (
    <section className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-lg font-medium">
          {page}{" "}
          {data && (
            <span className="ml-1 text-xs text-text-secondary">
              Revision {data.revision}
            </span>
          )}
        </h2>
        <Button variant="secondary" size="sm" onClick={() => refresh()}>
          Refresh inventory
        </Button>
      </div>
      {error ? (
        <p role="alert">{error}</p>
      ) : (
        notice && <p role="status">{notice}</p>
      )}
      {data ? (
        <Editor data={data} page={page} refresh={refresh} />
      ) : (
        !error && <p>Reading access inventory…</p>
      )}
    </section>
  );
}

function Editor({
  data: d,
  page,
  refresh,
}: {
  data: Inventory;
  page: string;
  refresh: (message?: string) => void;
}) {
  const [edit, setEdit] = useState<Edit>();
  const [review, setReview] = useState<{ item: Review; key: string }>();
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [query, setQuery] = useState("");
  const [subject, setSubject] = useState("");
  const [provider, setProvider] = useState("local");
  const [entry, setEntry] = useState("");
  const [ctrl] = useState(() => new AbortController());
  useEffect(() => () => ctrl.abort(), [ctrl]);
  const group = (id: string) => d.groups.find((g) => g.ID === id);
  const principal = (id: string) => d.principals.find((p) => p.ID === id);
  const label = (id: string) => {
    const p = principal(id);
    const g = group(id);
    if (g) return g.Name + " · group · " + g.Instance;
    if (p) return p.DisplayName + " · " + p.Instance + " · " + p.ID.slice(0, 8);
    return id;
  };
  const slot = (id: string) => d.catalog.find((e) => e.ID === id);
  const slotName = (id: string) => {
    const e = slot(id);
    return e ? [e.TargetID, e.Namespace, e.Role].join(" / ") : id;
  };
  const chosen = slot(entry);
  const visible = (value: string) =>
    value.toLowerCase().includes(query.trim().toLowerCase());
  const grants = d.grants.filter((g) => !g.RevokedAt);
  const inherited = (p: string) =>
    d.memberships.filter((m) => m.PrincipalID === p).map((m) => m.GroupID);
  const actorLabel = (id: string) => label(id);
  function begin(name: string, change: Record<string, unknown>) {
    setError("");
    setEdit({ name, change });
  }
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (!edit || busy) return;
    const reason = new FormData(event.currentTarget).get("reason");
    setBusy(true);
    setError("");
    try {
      if (!review) {
        const { data } = await api<Review>("/v1/admin/access/preview", {
          method: "POST",
          signal: ctrl.signal,
          body: JSON.stringify({ ...edit.change, Reason: reason }),
        });
        if (data.Revision !== d.revision) {
          refresh("Inventory changed. Select the change again.");
          return;
        }
        setReview({ item: data, key: crypto.randomUUID() });
      } else {
        if (Date.parse(review.item.ExpiresAt) <= Date.now()) {
          refresh("Review expired. Select the change again.");
          return;
        }
        const { data } = await api<{ revision: number }>(
          "/v1/admin/access/commit",
          {
            method: "POST",
            signal: ctrl.signal,
            headers: { "Idempotency-Key": review.key },
            body: JSON.stringify({ previewId: review.item.ID }),
          },
        );
        if (!ctrl.signal.aborted)
          refresh(
            "Revision " +
              data.revision +
              " saved." +
              (review.item.Targets?.length
                ? " Check Targets for reconciliation status."
                : ""),
          );
      }
    } catch (e) {
      if (e instanceof ApiError && e.status === 409) {
        if (e.message.includes("local administrator")) {
          setError(
            "Keep at least one active local administrator who can sign in.",
          );
          return;
        }
        refresh(
          "Access changed. Review the current inventory before trying again.",
        );
        return;
      }
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  }
  if (edit)
    return (
      <form onSubmit={submit} className={card}>
        <h3 className="font-semibold">{edit.name}</h3>
        <label className="block">
          Reason
          <input
            name="reason"
            required
            maxLength={512}
            pattern={".*\\S.*"}
            className={field}
            readOnly={!!review}
          />
        </label>
        {review && (
          <>
            <p>
              Review expires {date(review.item.ExpiresAt)}.
              {!!review.item.Targets?.length &&
                " Kubernetes must confirm the target changes."}
            </p>
            <Effects item={review.item} label={label} />
          </>
        )}
        {error && <p role="alert">{error}</p>}
        <div className="flex gap-2">
          <Button type="submit" loading={busy}>
            {review ? "Confirm change" : "Preview impact"}
          </Button>
          <Button
            variant="secondary"
            disabled={busy}
            onClick={() => {
              setEdit(undefined);
              setReview(undefined);
              setError("");
            }}
          >
            Cancel
          </Button>
        </div>
      </form>
    );
  if (page === "History")
    return (
      <>
        {!d.history.length && <p>No changes committed.</p>}
        {d.history.map((h) => (
          <details key={h.revision} className={card}>
            <summary className="cursor-pointer break-words">
              Revision {h.revision} · {date(h.committedAt)} ·{" "}
              {h.review.Change.Reason}
            </summary>
            <p>Administrator {h.actor}</p>
            <Effects item={h.review} label={label} />
          </details>
        ))}
      </>
    );
  if (page === "Targets")
    return (
      <>
        <p className="break-all">
          Installation <code>{d.installationId}</code>
        </p>
        <Enrollment
          pending={d.pending}
          refresh={refresh}
          signal={ctrl.signal}
        />
        {!d.targets.length && <p>No enrolled clusters yet.</p>}
        {d.targets.map(({ Target: t, Status: s }) => (
          <article key={t.ID + t.Generation} className={card}>
            <h3 className="font-semibold">
              {t.ID} ·{" "}
              {!t.Current
                ? "Retired"
                : s.failure || (s.ready ? "Observed" : "Pending")}
            </h3>
            <p>
              Generation {t.Generation} · Desired revision {t.Revision}
            </p>
            <p>
              Last verification {date(s.observedAt)} · Credential expires{" "}
              {date(s.credentialExpiresAt)}
            </p>
            {!s.ready && (
              <p>
                Check the agent, certificate, namespace and approved role pins
                before retrying.
              </p>
            )}
            {d.catalog
              .filter(
                (e) => e.TargetID === t.ID && e.Generation === t.Generation,
              )
              .map((e) => (
                <details key={e.ID}>
                  <summary className="cursor-pointer">
                    {e.Namespace} / {e.Role}
                  </summary>
                  <p className="break-all">
                    Namespace UID {e.NamespaceUID} · Binding {e.BindingName} ·
                    Rules SHA-256 {e.RulesDigest}
                  </p>
                </details>
              ))}
          </article>
        ))}
      </>
    );
  const search = (
    <label className="block">
      Filter {page.toLowerCase()}
      <input
        type="search"
        className={field}
        value={query}
        onChange={(e) => setQuery(e.target.value)}
      />
    </label>
  );
  if (page === "Directory")
    return (
      <>
        <div className="grid gap-4 md:grid-cols-2">
          <form
            className={card}
            onSubmit={(e) => {
              e.preventDefault();
              const form = new FormData(e.currentTarget);
              const name = String(form.get("name")).trim();
              const instance = String(form.get("instance") ?? "local");
              begin("Create group " + name + " in " + instance, {
                CreateGroups: [
                  { Provider: provider, Instance: instance, Name: name },
                ],
              });
            }}
          >
            <h3 className="font-semibold">Create group</h3>
            <label className="block">
              Source
              <select
                className={field}
                value={provider}
                onChange={(e) => setProvider(e.target.value)}
              >
                <option value="local">Local</option>
                <option value="oidc">OIDC</option>
                <option value="ldap">LDAP</option>
              </select>
            </label>
            {provider !== "local" && (
              <label className="block">
                Provider ID
                <input name="instance" className={field} required />
              </label>
            )}
            <label className="block">
              Group name
              <input name="name" className={field} required maxLength={512} />
            </label>
            <Button type="submit">Create group</Button>
          </form>
          <form
            className={card}
            onSubmit={(e) => {
              e.preventDefault();
              const form = new FormData(e.currentTarget);
              const p = String(form.get("person")),
                g = String(form.get("group"));
              const add = !inherited(p).includes(g);
              begin(
                (add ? "Add " : "Remove ") +
                  label(p) +
                  (add ? " to " : " from ") +
                  label(g),
                { Members: [{ PrincipalID: p, GroupID: g, Add: add }] },
              );
            }}
          >
            <h3 className="font-semibold">Local membership</h3>
            <p>
              Directory memberships sync at sign-in. Only local groups can be
              edited here.
            </p>
            <label className="block">
              Member
              <select name="person" required className={field}>
                <option value="">Select a member</option>
                {d.principals.map((p) => (
                  <option key={p.ID} value={p.ID}>
                    {label(p.ID)}
                  </option>
                ))}
              </select>
            </label>
            <label className="block">
              Local group
              <select name="group" required className={field}>
                <option value="">Select a group</option>
                {d.groups
                  .filter((g) => g.Provider === "local")
                  .map((g) => (
                    <option key={g.ID} value={g.ID}>
                      {g.Name}
                    </option>
                  ))}
              </select>
            </label>
            <Button type="submit">Review membership change</Button>
          </form>
        </div>
        {search}
        <h3 className="font-semibold">Groups</h3>
        {d.groups
          .filter((g) => visible(label(g.ID)))
          .map((g) => (
            <p key={g.ID}>
              {g.Name} · {g.Provider} / {g.Instance} ·{" "}
              {d.memberships.filter((m) => m.GroupID === g.ID).length} members
            </p>
          ))}
        <h3 className="font-semibold">Users</h3>
        <ManagedLocalAccount />
        {!d.principals.length && <p>Users appear after their first sign-in.</p>}
        {d.principals
          .filter((p) => visible(label(p.ID)))
          .map((p) => (
            <article key={p.ID} className={card}>
              <div className="flex flex-wrap items-center justify-between gap-2">
                <strong>
                  {label(p.ID)} {p.PlatformAdmin && "· Platform administrator"}{" "}
                  {p.Deleted ? "· Deleted" : p.Suspended && "· Suspended"}
                </strong>
                {p.Provider === "local" &&
                  !p.Deleted &&
                  (!p.Suspended || p.PlatformAdmin) && (
                    <Button
                      size="sm"
                      variant="secondary"
                      onClick={() =>
                        begin(
                          (p.PlatformAdmin
                            ? "Remove platform administrator access from "
                            : "Make platform administrator · ") + label(p.ID),
                          {
                            Administrators: [
                              {
                                PrincipalID: p.ID,
                                Action: p.PlatformAdmin ? "demote" : "promote",
                              },
                            ],
                          },
                        )
                      }
                    >
                      {p.PlatformAdmin
                        ? "Remove administrator access"
                        : "Make administrator"}
                    </Button>
                  )}
                {!p.Deleted && (
                  <Button
                    size="sm"
                    variant={p.Suspended ? "secondary" : "danger"}
                    onClick={() =>
                      begin(
                        (p.Suspended ? "Reactivate " : "Suspend ") +
                          label(p.ID),
                        {
                          Suspend: [
                            { PrincipalID: p.ID, Suspend: !p.Suspended },
                          ],
                        },
                      )
                    }
                  >
                    {p.Suspended ? "Reactivate" : "Suspend"}
                  </Button>
                )}
              </div>
              <p>
                {p.Provider} · Last observed {date(p.ObservedAt)}{" "}
                {p.ExpiresAt && " · Expires " + date(p.ExpiresAt)}
              </p>
              <p>Groups · {inherited(p.ID).map(label).join(", ") || "None"}</p>
              {grants
                .filter(
                  (g) =>
                    g.PrincipalID === p.ID ||
                    inherited(p.ID).includes(g.GroupID),
                )
                .map((g) => (
                  <p key={g.ID}>
                    {slotName(g.EntryID)} ·{" "}
                    {g.GroupID ? "via " + label(g.GroupID) : "direct"}{" "}
                    {g.ExpiresAt && " · expires " + date(g.ExpiresAt)}
                  </p>
                ))}
            </article>
          ))}
      </>
    );
  return (
    <>
      <form
        className={card}
        onSubmit={(e) => {
          e.preventDefault();
          const form = new FormData(e.currentTarget);
          const grant = {
            ...(group(subject)
              ? { GroupID: subject }
              : { PrincipalID: subject }),
            EntryID: entry,
            ExpiresAt: time(form, "expiry"),
          };
          begin(
            "Grant " +
              slotName(entry) +
              " to " +
              label(subject) +
              (grant.ExpiresAt ? " until " + date(grant.ExpiresAt) : ""),
            { Add: [grant] },
          );
        }}
      >
        <h3 className="font-semibold">Assign a namespace role</h3>
        <div className="grid gap-3 md:grid-cols-3">
          <label>
            User or group
            <select
              className={field}
              required
              value={subject}
              onChange={(e) => setSubject(e.target.value)}
            >
              <option value="">Choose a recipient</option>
              {[...d.groups, ...d.principals.filter((p) => !p.Suspended)].map(
                (p) => (
                  <option key={p.ID} value={p.ID}>
                    {actorLabel(p.ID)}
                  </option>
                ),
              )}
            </select>
          </label>
          <label>
            Cluster / namespace / role
            <select
              required
              className={field}
              value={entry}
              onChange={(e) => setEntry(e.target.value)}
            >
              <option value="">Choose an approved role</option>
              {d.catalog
                .filter(
                  (e) =>
                    e.Approved &&
                    e.Namespace &&
                    d.targets.some(
                      ({ Target: t }) =>
                        t.Current &&
                        t.ID === e.TargetID &&
                        t.Generation === e.Generation,
                    ),
                )
                .map((e) => (
                  <option value={e.ID} key={e.ID}>
                    {slotName(e.ID)}
                  </option>
                ))}
            </select>
          </label>
          <label>
            Expires (optional, local time)
            <input type="datetime-local" name="expiry" className={field} />
          </label>
        </div>
        {chosen && (
          <p>
            Read pods, services, deployments, replica sets, stateful sets and
            daemon sets.
            {chosen.Role === "kc-editor" &&
              " Also scale deployments and stateful sets, including to zero."}
          </p>
        )}
        <Button type="submit">Review assignment</Button>
      </form>
      {search}
      {grants.length === 0 && <p>No assignments.</p>}
      {grants
        .filter((g) =>
          visible(label(g.GroupID || g.PrincipalID) + slotName(g.EntryID)),
        )
        .map((g) => (
          <article key={g.ID} className={card}>
            <div className="flex flex-wrap items-center justify-between gap-3">
              <strong>
                {label(g.GroupID || g.PrincipalID)} · {slotName(g.EntryID)}
              </strong>
              <Button
                variant="danger"
                size="sm"
                onClick={() =>
                  begin(
                    "Revoke " +
                      slotName(g.EntryID) +
                      " from " +
                      label(g.GroupID || g.PrincipalID),
                    { Revoke: [g.ID] },
                  )
                }
              >
                Revoke
              </Button>
            </div>
            <p>
              Starts {date(g.StartsAt)} ·{" "}
              {g.ExpiresAt ? "Ends " + date(g.ExpiresAt) : "No expiry"}
            </p>
          </article>
        ))}
    </>
  );
}

function Effects({
  item,
  label,
}: {
  item: Review;
  label: (id: string) => string;
}) {
  function text(rows: NonNullable<Review["Effects"]>[number]["Before"]) {
    return (
      rows
        ?.map((r) =>
          [
            r.TargetID,
            r.Namespace,
            r.Role,
            r.GroupID ? "via " + label(r.GroupID) : "direct",
          ].join(" / "),
        )
        .join(", ") || "None"
    );
  }
  return (
    <div className="space-y-3">
      <p>
        Targets ·{" "}
        {item.Targets?.map((t) => t.ID).join(", ") ||
          "No current target changes"}
      </p>
      {item.Change.Administrators?.map((edit) => (
        <div
          key={edit.PrincipalID}
          className="border-l border-border-subtle pl-3"
        >
          <strong>{label(edit.PrincipalID)}</strong>
          <p>
            {edit.Action === "promote"
              ? "Member → Platform administrator"
              : "Platform administrator → Member"}
          </p>
          <p>
            Platform administrators can manage local users and grant access
            across clusters. Changing this role ends the user's sessions and
            leaves Kubernetes assignments unchanged.
          </p>
        </div>
      ))}
      {item.Change.Suspend?.map((edit) => (
        <p key={edit.PrincipalID}>
          {label(edit.PrincipalID)} ·{" "}
          {edit.Suspend
            ? "Active → Suspended. Current sessions end."
            : "Suspended → Active. A new sign-in is required."}
        </p>
      ))}
      {!item.Effects?.length && <p>No immediate change to workload access.</p>}
      {item.Effects?.map((e) => (
        <div className="border-l border-border-subtle pl-3" key={e.PrincipalID}>
          <strong>{label(e.PrincipalID)}</strong>
          <p>Before · {text(e.Before)}</p>
          <p>After · {text(e.After)}</p>
        </div>
      ))}
    </div>
  );
}

function validOrigin(raw: string) {
  try {
    const parsed = new URL(raw);
    return (
      /^https:\/\/[^/?#@\\\s]+:\d+$/.test(raw) &&
      !!parsed.hostname &&
      parsed.port !== "0"
    );
  } catch {
    return false;
  }
}

function Enrollment({
  pending,
  refresh,
  signal,
}: {
  pending: Inventory["pending"];
  refresh: (message: string) => void;
  signal: AbortSignal;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [key, setKey] = useState(() => crypto.randomUUID());
  async function submit(e: FormEvent<HTMLFormElement>, id?: string) {
    e.preventDefault();
    setBusy(true);
    setError("");
    const form = new FormData(e.currentTarget);
    try {
      if (id) {
        await api("/v1/admin/access/targets/" + encodeURIComponent(id), {
          method: "DELETE",
          signal,
        });
        if (!signal.aborted) refresh("Reservation cancelled.");
      } else {
        const apiServerUrl = String(form.get("url"));
        if (!validOrigin(apiServerUrl)) {
          setError(
            "Enter an HTTPS origin with an explicit port and no path or trailing slash.",
          );
          return;
        }
        await api("/v1/admin/access/targets", {
          method: "POST",
          signal,
          headers: { "Idempotency-Key": key },
          body: JSON.stringify({
            name: form.get("name"),
            apiServerUrl,
            caCert: form.get("ca"),
          }),
        });
        if (!signal.aborted)
          refresh(
            "Reservation created. Approve the agent before the reservation expires.",
          );
      }
    } catch (e) {
      setError(failure(e));
    } finally {
      setBusy(false);
    }
  }
  return (
    <>
      {pending.map((item) => (
        <form
          key={item.id}
          className={card}
          onSubmit={(e) => submit(e, item.id)}
        >
          <h3 className="font-semibold">
            {item.displayName || item.name} · {item.status}
          </h3>
          <p className="break-all">{item.apiServerUrl}</p>
          <p className="break-all">
            Target ID <code>{item.id}</code>
          </p>
          <p className="break-all">
            Generation <code>{item.generation}</code>
          </p>
          <p>Expires {date(item.expiresAt)}</p>
          {item.status === "pending" && (
            <Button variant="danger" type="submit" disabled={busy}>
              Cancel reservation
            </Button>
          )}
        </form>
      ))}
      <form
        className={card}
        onSubmit={(e) => submit(e)}
        onChange={() => setKey(crypto.randomUUID())}
      >
        <h3 className="font-semibold">Enroll a remote cluster</h3>
        <div className="grid gap-3 md:grid-cols-2">
          <label>
            Name
            <input name="name" required className={field} />
          </label>
          <label>
            API origin with port
            <input
              name="url"
              type="url"
              placeholder="https://api.example.org:6443"
              required
              className={field}
            />
          </label>
        </div>
        <label className="block">
          Cluster CA certificate (PEM)
          <textarea name="ca" required rows={4} className={field} />
        </label>
        <Button type="submit" loading={busy}>
          Reserve target
        </Button>
      </form>
      {error && <p role="alert">{error}</p>}
    </>
  );
}
