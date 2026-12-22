import { useCallback, useEffect, useRef, useState } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { NamespaceSelect } from "@/components/ui/NamespaceSelect.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";
import { esoApi } from "@/lib/eso-api.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";
import type {
  ExternalSecretWizardForm,
  ExternalSecretWizardStoreOption,
} from "@/src/islands/ExternalSecretWizard.tsx";
import { useLatest } from "@/src/lib/use-latest.ts";
import { useRowKeys } from "@/src/lib/use-row-keys.ts";

interface ExternalSecretFormProps {
  form: ExternalSecretWizardForm;
  errors: Record<string, string>;
  namespaces: string[];
  stores: ExternalSecretWizardStoreOption[];
  storesLoading: boolean;
  /** Set when a store list request failed, so an empty list is not read as none. */
  storesError?: string;
  onUpdate: (field: keyof ExternalSecretWizardForm, value: unknown) => void;
  onUpdateData: (
    index: number,
    field: "secretKey" | "key" | "property",
    value: string,
  ) => void;
  onAddDataItem: () => void;
  onRemoveDataItem: (index: number) => void;
  onPathFieldTouched: (index: number) => void;
}

const PATH_DEBOUNCE_MS = 300;

interface PathTarget {
  namespace: string;
  name: string;
  provider: string;
}

interface PathDiscoveryState {
  supported: boolean;
  provider: string;
  paths: string[];
  loading: boolean;
  error: string | null;
  truncated: boolean;
  /** True once the server has answered for the selected store. */
  probed: boolean;
}

const NOT_PROBED = {
  supported: false,
  paths: [],
  loading: false,
  error: null,
  truncated: false,
  probed: false,
};

function pathHint(d: PathDiscoveryState, storeKind: string | undefined) {
  if (d.loading) return "Loading paths…";
  if (d.error) return d.error;
  if (d.supported) {
    const n = d.paths.length;
    // Also empty when the user may not list Secrets, so claim nothing more.
    if (n === 0) return "No Secret names to suggest. Enter the name by hand.";
    if (d.truncated) return `First ${n} Secret names. Type more to narrow.`;
    return `${n} Secret name${n === 1 ? "" : "s"} suggested`;
  }
  if (storeKind === "ClusterSecretStore") {
    return "Paths are not listed for a ClusterSecretStore. Enter the key by hand.";
  }
  if (d.probed)
    return "This provider does not list paths. Enter the key by hand.";
  return "The name or path of the secret in the store.";
}

export function ExternalSecretForm({
  form,
  errors,
  namespaces,
  stores,
  storesLoading,
  storesError,
  onUpdate,
  onUpdateData,
  onAddDataItem,
  onRemoveDataItem,
  onPathFieldTouched,
}: ExternalSecretFormProps) {
  // Path-discovery state. The Kubernetes provider typeahead populates `paths`;
  // other providers leave `supported` false so the row renders a free-text
  // input with helper text.
  const [discovery, setDiscovery] = useState<PathDiscoveryState>({
    ...NOT_PROBED,
    provider: "",
  });

  // A SecretStore is only usable from its own namespace.
  const storeOptions = stores.filter(
    (s) =>
      s.kind === form.storeRefKind &&
      (s.kind === "ClusterSecretStore" || s.namespace === form.namespace),
  );

  // Resolve the selected store (by name + kind) to surface its provider so the
  // form can decide whether to enable typeahead.
  const selectedStore = storeOptions.find((s) => s.name === form.storeRefName);
  // The debounced fetch fires after the render that scheduled it, so it reads
  // the store and discovery state current when it runs.
  const storeKind = selectedStore?.kind;
  const storeName = selectedStore?.name;
  const storeNamespace = selectedStore?.namespace;
  const storeProvider = selectedStore?.provider;
  const selectedStoreRef = useLatest(selectedStore);

  const dataRows = useRowKeys(form.data.length);
  function removeRow(index: number) {
    dataRows.removeAt(index);
    onRemoveDataItem(index);
  }

  // Track the latest fetch sequence so a stale response cannot overwrite a
  // newer one. AbortController cancels in-flight fetches when the user keeps
  // typing.
  const fetchSeq = useRef(0);
  const abortRef = useRef<AbortController | null>(null);
  const debounceHandle = useRef<ReturnType<typeof setTimeout> | null>(null);

  // Shared fetch helper used by both the store-change probe and the debounced
  // typeahead. Cancels any in-flight request via abortRef, increments fetchSeq
  // for stale-response guards, and always drives the same discovery state.
  const fetchPaths = useCallback((target: PathTarget, prefix?: string) => {
    if (abortRef.current) abortRef.current.abort();
    abortRef.current = new AbortController();
    const seq = ++fetchSeq.current;
    const signal = abortRef.current.signal;

    setDiscovery((prev) => ({ ...prev, loading: true, error: null }));
    esoApi
      .listStorePaths(target.namespace, target.name, prefix, signal)
      .then((resp) => {
        if (seq !== fetchSeq.current) return;
        setDiscovery({
          supported: !!resp.data.supported,
          provider: resp.data.provider ?? "",
          paths: resp.data.paths ?? [],
          loading: false,
          error: null,
          truncated: !!resp.data.truncated,
          probed: true,
        });
      })
      .catch((err) => {
        if (seq !== fetchSeq.current) return;
        // Ignore abort errors — they're caused by our own cancellation.
        if (err instanceof DOMException && err.name === "AbortError") return;
        setDiscovery({
          ...NOT_PROBED,
          provider: target.provider,
          error: "Could not load paths. Enter the key by hand.",
        });
      });
  }, []);

  // Probe path-discovery support whenever the selected store changes. A
  // kubernetes-provider store flips `supported=true` and seeds an initial
  // (prefix-empty) listing; other providers report `supported=false`.
  useEffect(() => {
    if (storeKind !== "SecretStore" || storeName === undefined) {
      // ClusterSecretStore + missing store: typeahead off until the user picks
      // a namespaced store. ClusterSecretStores can't be probed by this
      // endpoint (it requires a namespace).
      setDiscovery({ ...NOT_PROBED, provider: storeProvider ?? "" });
      return;
    }
    fetchPaths({
      namespace: storeNamespace ?? "",
      name: storeName,
      provider: storeProvider ?? "",
    });
    return () => {
      // Cancel in-flight store probe on cleanup (store change or unmount).
      if (abortRef.current) abortRef.current.abort();
    };
  }, [fetchPaths, storeKind, storeName, storeNamespace, storeProvider]);

  // Re-fetch with a debounced prefix when the user types in any data-item
  // path field on a Kubernetes-provider store.
  function handlePathInput(index: number, value: string) {
    onUpdateData(index, "key", value);
    onPathFieldTouched(index);

    if (
      !discovery.supported ||
      !selectedStore ||
      selectedStore.kind !== "SecretStore"
    ) {
      return;
    }

    if (debounceHandle.current !== null) {
      clearTimeout(debounceHandle.current);
    }
    debounceHandle.current = setTimeout(() => {
      debounceHandle.current = null;
      const current = selectedStoreRef.current;
      if (current?.kind !== "SecretStore") return;
      fetchPaths(
        {
          namespace: current.namespace ?? "",
          name: current.name,
          provider: current.provider,
        },
        value,
      );
    }, PATH_DEBOUNCE_MS);
  }

  // Cleanup pending timer + abort controller on unmount.
  useEffect(() => {
    return () => {
      if (debounceHandle.current !== null) clearTimeout(debounceHandle.current);
      if (abortRef.current) abortRef.current.abort();
    };
  }, []);

  // Auto-derive targetSecretName from name until user touches it.
  function handleNameChange(value: string) {
    onUpdate("name", value);
    if (!form.targetSecretNameTouched) {
      onUpdate("targetSecretName", value);
    }
  }

  return (
    <div className="max-w-2xl space-y-5">
      <div className="grid grid-cols-2 gap-4">
        <Input
          id="es-name"
          label="Name"
          required
          value={form.name}
          onChange={(e) => handleNameChange(e.currentTarget.value)}
          placeholder="my-app-config"
          error={errors.name}
        />
        <NamespaceSelect
          value={form.namespace}
          namespaces={namespaces}
          error={errors.namespace}
          onChange={(ns) => onUpdate("namespace", ns)}
        />
      </div>

      <div className="grid grid-cols-2 gap-4">
        <div className="space-y-1">
          <label
            htmlFor="es-store-kind"
            className="block text-sm font-medium text-text-secondary"
          >
            Store kind
          </label>
          <select
            id="es-store-kind"
            className={FORM_CONTROL_CLASS}
            value={form.storeRefKind}
            onChange={(e) =>
              onUpdate(
                "storeRefKind",
                e.currentTarget.value as "SecretStore" | "ClusterSecretStore",
              )
            }
          >
            <option value="SecretStore">SecretStore</option>
            <option value="ClusterSecretStore">ClusterSecretStore</option>
          </select>
        </div>

        <div className="space-y-1">
          <div className="flex items-baseline gap-0.5">
            <label
              htmlFor="es-store-name"
              className="block text-sm font-medium text-text-secondary"
            >
              Store
            </label>
            <span aria-hidden="true" className="text-sm text-danger">
              *
            </span>
          </div>
          <select
            id="es-store-name"
            className={FORM_CONTROL_CLASS}
            value={form.storeRefName}
            onChange={(e) => onUpdate("storeRefName", e.currentTarget.value)}
            aria-invalid={errors["storeRef.name"] ? "true" : undefined}
            aria-describedby={
              errors["storeRef.name"] ? "es-store-name-error" : undefined
            }
            disabled={storesLoading}
          >
            <option value="">
              {storesLoading ? "Loading…" : "Select a store"}
            </option>
            {storeOptions.map((s) => (
              <option key={s.name} value={s.name}>
                {s.name}
                {s.provider ? ` (${s.provider})` : ""}
              </option>
            ))}
          </select>
          {storesError ? (
            <p className="text-sm text-danger">{storesError}</p>
          ) : (
            !storesLoading &&
            storeOptions.length === 0 && (
              <p className="text-xs text-text-muted">
                {form.storeRefKind === "SecretStore"
                  ? "No SecretStore listed in this namespace."
                  : "No ClusterSecretStore listed."}
              </p>
            )
          )}
          {errors["storeRef.name"] && (
            <p id="es-store-name-error" className="text-sm text-danger">
              {errors["storeRef.name"]}
            </p>
          )}
        </div>
      </div>

      <div className="grid grid-cols-2 gap-4">
        <Input
          id="es-target"
          label="Target Secret name"
          required
          value={form.targetSecretName}
          onChange={(e) => {
            onUpdate("targetSecretName", e.currentTarget.value);
            onUpdate("targetSecretNameTouched", true);
          }}
          placeholder={form.name || "my-app-config"}
          description="The Kubernetes Secret ESO will create or update."
          error={errors.targetSecretName}
        />
        <Input
          id="es-refresh"
          label="Refresh interval"
          value={form.refreshInterval}
          onChange={(e) => onUpdate("refreshInterval", e.currentTarget.value)}
          placeholder="1h"
          description="A Go duration such as 30m. Blank uses ESO's default; 0 reads once without polling."
          error={errors.refreshInterval}
        />
      </div>

      <div className="space-y-3">
        <div className="flex items-center justify-between">
          <h3 className="text-sm font-medium text-text-primary">Data items</h3>
          <AddButton onClick={onAddDataItem}>Add data item</AddButton>
        </div>
        {errors.data && <p className="text-sm text-danger">{errors.data}</p>}

        {form.data.map((item, idx) => (
          <div
            key={dataRows.keyAt(idx)}
            className="rounded-md border border-border-primary p-4 space-y-3"
          >
            <div className="flex items-center justify-between">
              <span className="text-sm font-medium text-text-secondary">
                Data item {idx + 1}
              </span>
              {form.data.length > 1 && (
                <RemoveButton
                  onClick={() => removeRow(idx)}
                  title={`Remove data item ${idx + 1}`}
                />
              )}
            </div>
            <div className="grid grid-cols-2 gap-3">
              <Input
                id={`es-data-${idx}-secretkey`}
                label="Secret key"
                required
                value={item.secretKey}
                onChange={(e) =>
                  onUpdateData(idx, "secretKey", e.currentTarget.value)
                }
                placeholder="DB_PASSWORD"
                error={errors[`data[${idx}].secretKey`]}
              />
              <Input
                id={`es-data-${idx}-property`}
                label="Property (optional)"
                value={item.property}
                onChange={(e) =>
                  onUpdateData(idx, "property", e.currentTarget.value)
                }
                placeholder="db_password"
                description="Sub-key inside the remote object. Leave blank to use the whole value."
              />
            </div>
            <div className="space-y-1">
              <div className="flex items-baseline gap-0.5">
                <label
                  htmlFor={`es-data-${idx}-key`}
                  className="block text-sm font-medium text-text-secondary"
                >
                  Remote key
                </label>
                <span aria-hidden="true" className="text-sm text-danger">
                  *
                </span>
              </div>
              <input
                id={`es-data-${idx}-key`}
                type="text"
                list={discovery.supported ? `es-data-${idx}-paths` : undefined}
                value={item.key}
                onChange={(e) => handlePathInput(idx, e.currentTarget.value)}
                placeholder={
                  discovery.supported
                    ? "Start typing to search…"
                    : "secret/data/myapp"
                }
                className={FORM_CONTROL_CLASS}
                aria-invalid={
                  errors[`data[${idx}].remoteRef.key`] ? "true" : undefined
                }
                aria-describedby={`es-data-${idx}-hint`}
              />
              {discovery.supported && (
                <datalist id={`es-data-${idx}-paths`}>
                  {discovery.paths.map((p) => (
                    <option key={p} value={p} />
                  ))}
                </datalist>
              )}
              <p id={`es-data-${idx}-hint`} className="text-xs text-text-muted">
                {pathHint(discovery, selectedStore?.kind)}
              </p>
              {errors[`data[${idx}].remoteRef.key`] && (
                <p className="text-sm text-danger">
                  {errors[`data[${idx}].remoteRef.key`]}
                </p>
              )}
            </div>
          </div>
        ))}
      </div>
    </div>
  );
}
