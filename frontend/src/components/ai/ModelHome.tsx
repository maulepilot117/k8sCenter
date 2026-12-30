import { type ReactNode, useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/Button.tsx";
import {
  type ModelCatalog,
  type ModelChoice,
  modelCatalog,
  savedModel,
  selectModel,
} from "@/lib/ai-api.ts";
import { type Connection, providerNames } from "@/lib/ai-editors.ts";
import { ApiError, apiGet, apiPost, apiPut } from "@/lib/api.ts";
import { uuidv4 } from "@/lib/uuid.ts";
import { FORM_CONTROL_CLASS as input } from "@/lib/wizard-constants.ts";
import { Connections } from "./Connections.tsx";
import { modelIdError } from "./LocalProviderSetup.tsx";

type SavedPayer = { revision: number; label: string };
type Route = Connection & { owned?: boolean };
type Terms = Pick<ModelChoice, "billing" | "dataScope">;
export function Destination({
  choice,
  chat = false,
}: {
  choice: Terms & { endpoint: string };
  chat?: boolean;
}) {
  return (
    <div className="space-y-1 wrap-anywhere text-xs leading-relaxed text-text-secondary">
      <strong className="text-text-primary">{choice.endpoint}</strong>
      <p>
        {choice.billing === "personal_key"
          ? "Your personal key pays"
          : "The connection owner pays"}
        . Provider charges may apply.
      </p>
      <p>
        {chat || choice.dataScope === "chat"
          ? "Only your conversation and assistant instructions are sent. No cluster data is collected."
          : "Sends your conversation and assistant instructions. Investigations also share authorized resource identity, status, dependency counts and event summaries."}
      </p>
    </div>
  );
}

export function selectionError(error: unknown) {
  if (error instanceof ApiError) {
    switch (error.reason) {
      case "model_auth":
        return "The provider rejected the key. Update the connection and try again.";
      case "model_id":
        return "Check the exact model ID and whether the provider makes it available to this key.";
      case "model_trust":
        return "Check the approved HTTPS endpoint, pinned address and trusted certificate with your operator.";
      case "model_metadata":
        return "Model details could not be checked. Check connectivity to the provider and the model ID.";
    }
    if (error.status === 409)
      return "Model access changed. Refresh and review the destination before selecting again.";
    if (error.status === 403)
      return "Access denied. Check the connection owner, audience and cluster permissions.";
  }
  return "Could not confirm the model. Refresh to check your settings before trying again.";
}

function useRequest() {
  const active = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  useEffect(() => () => active.current?.abort(), []);
  async function run(work: (s: AbortSignal) => Promise<void>) {
    if (active.current) return;
    const c = new AbortController();
    active.current = c;
    setBusy(true);
    setError("");
    try {
      await work(c.signal);
    } catch (e) {
      if (!c.signal.aborted) setError(selectionError(e));
    } finally {
      active.current = null;
      if (!c.signal.aborted) setBusy(false);
    }
  }
  return { busy, run, error };
}

export function ModelHome({
  admin,
  clusterId,
  children,
}: {
  admin: boolean;
  clusterId: string;
  children: (governed: boolean) => ReactNode;
}) {
  const [data, setData] = useState<{
    catalog: ModelCatalog;
    connections: Route[];
  }>();
  const [failed, setFailed] = useState(false);
  const [advanced, setAdvanced] = useState(false);
  const [payer, setPayer] = useState<SavedPayer>();
  function reload(saved?: SavedPayer) {
    setPayer(saved);
    setData(undefined);
    setFailed(false);
  }
  useEffect(() => {
    if (data || failed) return;
    const c = new AbortController();
    const { signal } = c;
    async function load() {
      const catalog = await modelCatalog(clusterId, signal);
      const connections =
        catalog.governed && !admin
          ? []
          : ((
              await apiGet<Route[]>(
                admin ? "/v1/ai/admin/connections" : "/v1/ai/me/connections",
                { clusterId, signal },
              )
            ).data ?? []);
      if (!signal.aborted) setData({ catalog, connections });
    }
    void load().catch(() => {
      if (!signal.aborted) setFailed(true);
    });
    return () => c.abort();
  }, [admin, clusterId, data, failed]);
  if (data?.catalog.governed && !admin) return children(true);
  if (!data && !failed) return <p role="status">Loading AI settings…</p>;

  return (
    <div className="space-y-5 text-sm text-text-primary">
      {failed ? (
        <p role="alert">
          Model access could not be checked. Refresh to try again.
        </p>
      ) : (
        data &&
        !advanced && (
          <section className="min-w-0 space-y-5 rounded-xl border border-border-subtle bg-surface p-4 wrap-anywhere sm:p-6">
            {payer &&
              payer.revision === data.catalog.defaultRevision &&
              savedModel(data.catalog)?.billing === "personal_key" && (
                <p role="status">
                  Saved personal key {payer.label} for your default model.
                </p>
              )}
            {data.catalog.governed ? (
              <p>
                Cluster policies control model access. Review your allowed
                models in AI Preferences or manage grants in Governance.
              </p>
            ) : (
              <Picker
                {...data}
                admin={admin}
                clusterId={clusterId}
                reload={reload}
              />
            )}
            <Connections
              simple={!data.catalog.governed}
              admin={admin}
              settings={{
                connections: data.connections,
                gatewayOnly: data.catalog.gatewayOnly,
              }}
              reload={reload}
            />
          </section>
        )
      )}
      <div className="flex flex-wrap gap-2">
        {!admin && (
          <Button
            size="sm"
            variant="secondary"
            onClick={() => {
              if (advanced) reload();
              setAdvanced(!advanced);
            }}
          >
            {advanced ? "Back to model selection" : "Usage and preferences"}
          </Button>
        )}
        {!advanced && (
          <Button size="sm" variant="ghost" onClick={() => reload()}>
            Refresh
          </Button>
        )}
      </div>
      {advanced && children(false)}
    </div>
  );
}

function Picker({
  catalog,
  connections,
  clusterId,
  admin,
  reload,
}: {
  catalog: ModelCatalog;
  connections: Route[];
  clusterId: string;
  admin: boolean;
  reload: (saved?: SavedPayer) => void;
}) {
  const routes = connections.filter(
    (c) => admin && c.shared && c.owned && (c.hasCredential || c.allowPersonal),
  );
  const selected = savedModel(catalog);
  const [id, setId] = useState(
    selected?.accessId ??
      (catalog.defaultRevision === 0 && catalog.models.length === 1
        ? catalog.models[0].accessId
        : ""),
  );
  const existing = catalog.models.find((m) => m.accessId === id);
  const [routeId, setRouteId] = useState(
    routes.length === 1 ? routes[0].id : "",
  );
  const route = routes.find((c) => c.id === (existing?.routeId ?? routeId));
  if (!routes.length && !catalog.models.length)
    return !admin ? (
      <p>No models have been shared with you on {clusterId}.</p>
    ) : null;
  return (
    <div className="space-y-4 border-b border-border-subtle pb-5">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-base font-semibold">Model for {clusterId}</h2>
        {selected && (
          <a className="font-medium text-accent hover:underline" href="/ai">
            Open AI workspace
          </a>
        )}
      </div>
      {catalog.defaultRevision > 0 && !selected && (
        <p className="text-warning">
          Your previous selection is unavailable. Choose a model again.
        </p>
      )}
      {catalog.models.length > 0 && (
        <label className="block">
          Available models
          <select
            className={input}
            value={id}
            onChange={(e) => setId(e.target.value)}
          >
            <option value="">
              {routes.length ? "Choose a new model" : "Select a model"}
            </option>
            {catalog.models.map((m) => (
              <option key={m.accessId} value={m.accessId}>
                {m.model} · {m.endpoint}
                {selected === m ? " · Default" : ""}
              </option>
            ))}
          </select>
        </label>
      )}
      {!existing && routes.length > 1 && (
        <label className="block">
          Provider connection
          <select
            className={input}
            value={routeId}
            onChange={(e) => setRouteId(e.target.value)}
          >
            <option value="">Choose a connection</option>
            {routes.map((r) => (
              <option value={r.id} key={r.id}>
                {providerNames[r.kind ?? ""]} · {r.endpoint} ·{" "}
                {r.id.slice(0, 8)}
              </option>
            ))}
          </select>
        </label>
      )}
      {(existing || route) && (
        <ModelForm
          key={existing?.accessId ?? route?.id}
          {...{ existing, route, clusterId, connections, catalog, reload }}
        />
      )}
    </div>
  );
}

function ModelForm({
  existing,
  route,
  clusterId,
  connections,
  catalog,
  reload,
}: {
  existing?: ModelChoice;
  route?: Route;
  clusterId: string;
  connections: Route[];
  catalog: ModelCatalog;
  reload: (saved?: SavedPayer) => void;
}) {
  const { run, busy, error } = useRequest();
  const [model, setModel] = useState(existing?.model ?? "");
  const [list, setList] = useState<string[]>();
  const [people, setPeople] = useState(existing?.audience?.join("\n") ?? "");
  const [published, setPublished] = useState(false);
  const [scope, setScope] = useState<Terms["dataScope"]>(
    existing?.dataScope ?? "summaries",
  );
  const [billing, setBilling] = useState<Terms["billing"]>(
    existing?.billing ??
      (route?.hasCredential ? "shared_credential" : "personal_key"),
  );
  const [keyId, setKeyId] = useState("");
  const editable = !!route && (!existing || existing.owned);
  const personal = billing === "personal_key";
  const keys = connections.filter(
    (c) =>
      !c.shared &&
      c.hasCredential &&
      c.templateId === existing?.routeId &&
      c.templateRev === existing?.routeRev,
  );
  const key = keys.length === 1 ? keys[0] : keys.find((c) => c.id === keyId);
  const audience = people
    .split("\n")
    .map((p) => p.trim())
    .filter(Boolean);
  const changed =
    !existing ||
    existing.billing !== billing ||
    existing.dataScope !== scope ||
    JSON.stringify(existing.audience ?? []) !== JSON.stringify(audience);
  const current =
    existing &&
    savedModel(catalog) === existing &&
    !changed &&
    !(personal && keyId);
  const issue = modelIdError(route?.kind, model.trim());
  const discovery =
    !existing &&
    route &&
    ["anthropic", "gemini", "openai"].includes(route.kind ?? "") &&
    route.hasCredential;
  const needsKey = personal && !key;
  const submit = () =>
    run(async (signal) => {
      if (published) return;
      let choice = existing;
      if (changed && editable && route) {
        choice = (
          await apiPut<ModelChoice>(
            "/v1/ai/admin/model-access",
            {
              operationId: uuidv4(),
              accessId: existing?.accessId,
              accessRev: existing?.accessRev,
              routeId: route.id,
              routeRev: route.revision,
              model: model.trim(),
              audience,
              billing,
              dataScope: scope,
            },
            { clusterId, signal },
          )
        ).data;
        signal.throwIfAborted();
        setPublished(true);
      }
      if (!choice?.accessId) throw Error();
      if (needsKey) return reload();
      const revision = await selectModel(
        clusterId,
        signal,
        catalog.defaultRevision,
        choice,
        personal ? key : undefined,
      );
      reload(
        personal && key
          ? { revision, label: `${key.id.slice(0, 8)} · v${key.revision}` }
          : undefined,
      );
    });
  return (
    <form
      className="space-y-3"
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      <fieldset className="min-w-0 space-y-3" disabled={busy || published}>
        {!existing && (
          <>
            {discovery && (
              <Button
                size="sm"
                type="button"
                variant="secondary"
                onClick={() =>
                  void run(async (signal) => {
                    const { data } = await apiPost<{
                      models: { model: string }[];
                    }>(
                      "/v1/ai/admin/models/discover",
                      { routeId: route.id, routeRev: route.revision },
                      { clusterId, signal },
                    );
                    if (!signal.aborted)
                      setList(data.models.map((m) => m.model));
                  })
                }
              >
                Fetch models
              </Button>
            )}
            <label className="block">
              Model ID
              <input
                required
                className={input}
                value={model}
                list="model-list"
                onChange={(e) => setModel(e.target.value)}
                placeholder="Exact provider model ID"
              />
            </label>
            <datalist id="model-list">
              {list?.map((m) => (
                <option value={m} key={m} />
              ))}
            </datalist>
            {list?.length === 0 && (
              <p>Enter the exact model ID from your provider.</p>
            )}
            {issue && (
              <p role="alert" className="text-warning">
                {issue}
              </p>
            )}
          </>
        )}
        {editable && (
          <details className="text-sm text-text-secondary">
            <summary className="cursor-pointer font-medium text-accent">
              Access ·{" "}
              {audience.length
                ? "You and " + audience.length + " others"
                : "Only you"}{" "}
              · {scope === "chat" ? "Chat only" : "Chat and summaries"}
            </summary>
            <div className="mt-3 space-y-3">
              <label className="block">
                Share with user IDs (one per line)
                <textarea
                  className={input}
                  placeholder="Leave empty for only you"
                  value={people}
                  onChange={(e) => setPeople(e.target.value)}
                />
              </label>
              <label className="flex items-center gap-2">
                <input
                  type="radio"
                  name="payer"
                  checked={!personal}
                  disabled={!route?.hasCredential}
                  onChange={() => setBilling("shared_credential")}
                />
                Use this connection
              </label>
              <label className="flex items-center gap-2">
                <input
                  type="radio"
                  name="payer"
                  checked={personal}
                  disabled={!route?.allowPersonal}
                  onChange={() => setBilling("personal_key")}
                />
                Require personal key
              </label>
              {!route?.allowPersonal && (
                <p className="text-xs">
                  Enable personal keys on the connection to offer this option.
                </p>
              )}
              <label className="flex items-center gap-2">
                <input
                  type="checkbox"
                  checked={scope === "summaries"}
                  onChange={(e) =>
                    setScope(e.target.checked ? "summaries" : "chat")
                  }
                />
                Include authorized resource summaries for investigations
              </label>
            </div>
          </details>
        )}
        <Destination
          choice={{
            billing,
            dataScope: scope,
            endpoint: existing?.endpoint ?? route?.endpoint ?? "",
          }}
        />
        {personal && keys.length > 1 && (
          <label className="block">
            Personal key
            <select
              className={input}
              value={keyId}
              onChange={(e) => setKeyId(e.target.value)}
            >
              <option value="">Choose your key</option>
              {keys.map((k) => (
                <option key={k.id} value={k.id}>
                  {k.id.slice(0, 8)} · v{k.revision}
                </option>
              ))}
            </select>
          </label>
        )}
        {needsKey && !current && (
          <p>
            Choose or add your personal key in{" "}
            <a className="text-accent" href="/settings/ai-preferences">
              AI Preferences
            </a>{" "}
            to use this model.
          </p>
        )}
        {current ? (
          <p role="status" className="font-medium text-accent">
            Default model · {existing.model}
          </p>
        ) : (
          <Button
            type="submit"
            loading={busy}
            disabled={!model.trim() || !!issue || (needsKey && !changed)}
          >
            {needsKey
              ? "Save access"
              : changed && (existing || audience.length > 0)
                ? "Save access and use model"
                : "Use model"}
          </Button>
        )}
      </fieldset>
      {error && (
        <p role="alert" className="text-warning">
          {error}
        </p>
      )}
      {published && error && (
        <div className="space-y-2">
          <p>
            Access was saved. Refresh to check the default model before trying
            again.
          </p>
          <Button type="button" variant="secondary" onClick={() => reload()}>
            Reload saved models
          </Button>
        </div>
      )}
    </form>
  );
}
