import { useRef, useState } from "react";
import { AddButton } from "@/components/ui/AddButton.tsx";
import { Input } from "@/components/ui/Input.tsx";
import { RemoveButton } from "@/components/ui/RemoveButton.tsx";

/**
 * 1Password Connect provider form for SecretStoreWizard.
 *
 * ESO provider key: "onepassword" (corrected from the U18 placeholder
 * "onepasswordsdk" — ESO v1beta1 has no "onepasswordsdk" key; the only
 * 1Password provider is the Connect-based one).
 *
 * Writes into the wizard's `providerSpec: Record<string, unknown>` under:
 *   {
 *     connectHost: string,               // HTTPS URL of the Connect server
 *     auth: {
 *       secretRef: {
 *         connectTokenSecretRef: { name: string, key: string }
 *       }
 *     },
 *     vaults: Record<string, number>     // vault name → search priority
 *   }
 *
 * The vaults section is driven by a dynamic list editor (add / remove rows)
 * since the provider accepts multiple vaults and uses the integer priority to
 * determine search order (lower integer = higher priority).
 */

export interface OnePasswordFormProps {
  spec: Record<string, unknown>;
  errors: Record<string, string>;
  onUpdateSpec: (spec: Record<string, unknown>) => void;
  /** Reports rows the vaults map cannot carry, so the wizard can refuse them. */
  onProblem?: (message: string | null) => void;
}

/** A single entry in the vaults editor. */
interface VaultEntry {
  /** Stable row identity for React keys; never sent to the spec. */
  id: number;
  name: string;
  priority: string; // kept as string for the input; parsed to int on emit
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

function getStr(spec: Record<string, unknown>, key: string): string {
  const v = spec[key];
  return typeof v === "string" ? v : "";
}

function getTokenRef(spec: Record<string, unknown>): Record<string, string> {
  const auth = spec.auth as Record<string, unknown> | undefined;
  const secretRef = auth?.secretRef as Record<string, unknown> | undefined;
  const tokenRef = secretRef?.connectTokenSecretRef as
    | Record<string, string>
    | undefined;
  return tokenRef ?? {};
}

/** Read the vaults map from the spec and convert to editor rows. */
function vaultsToRows(
  spec: Record<string, unknown>,
  nextId: () => number,
): VaultEntry[] {
  const raw = spec.vaults as Record<string, unknown> | undefined;
  if (!raw || typeof raw !== "object") return [];
  return Object.entries(raw).map(([name, priority]) => ({
    id: nextId(),
    name,
    priority: String(priority ?? ""),
  }));
}

/** Convert editor rows back to the map shape ESO expects. */
function rowsToVaultsMap(rows: VaultEntry[]): Record<string, number> {
  const out: Record<string, number> = {};
  for (const row of rows) {
    if (row.name.trim() === "") continue;
    const p = parseInt(row.priority, 10);
    out[row.name.trim()] = Number.isNaN(p) ? 1 : p;
  }
  return out;
}

function rowsProblem(rows: VaultEntry[]): string | null {
  const seen = new Set<string>();
  for (const row of rows) {
    const name = row.name.trim();
    const priority = row.priority.trim();
    if (name === "") {
      if (priority === "" || priority === "1") continue;
      return "Every vault with a priority needs a name";
    }
    if (seen.has(name)) return `Vault ${name} is listed twice`;
    seen.add(name);
    if (priority !== "" && !/^-?\d+$/.test(priority)) {
      return `Priority for ${name} must be a whole number`;
    }
  }
  return null;
}

// ---------------------------------------------------------------------------
// Component
// ---------------------------------------------------------------------------

export function OnePasswordForm({
  spec,
  errors,
  onUpdateSpec,
  onProblem,
}: OnePasswordFormProps) {
  // Vault rows managed locally as strings to preserve the in-progress input
  // before it's converted to a number. Initialised once from spec; subsequent
  // spec changes come back through onUpdateSpec.
  const idCounter = useRef(0);
  const nextId = () => idCounter.current++;
  const [rows, setRows] = useState<VaultEntry[]>(() => {
    const initialRows = vaultsToRows(spec, nextId);
    return initialRows.length > 0
      ? initialRows
      : [{ id: nextId(), name: "", priority: "1" }];
  });
  // Edits compute from the latest rows, so two events before a re-render
  // build on each other instead of the last one overwriting the first.
  const rowsRef = useRef(rows);

  function patchTop(field: string, value: string) {
    const next = { ...spec };
    if (value === "") delete next[field];
    else next[field] = value;
    onUpdateSpec(next);
  }

  function patchTokenRef(patch: Record<string, string>) {
    const auth = (spec.auth as Record<string, unknown>) ?? {};
    const secretRef = (auth.secretRef as Record<string, unknown>) ?? {};
    const existing =
      (secretRef.connectTokenSecretRef as Record<string, string>) ?? {};
    onUpdateSpec({
      ...spec,
      auth: {
        ...auth,
        secretRef: {
          ...secretRef,
          connectTokenSecretRef: { ...existing, ...patch },
        },
      },
    });
  }

  function commitRows(updated: VaultEntry[]) {
    rowsRef.current = updated;
    setRows(updated);
    onProblem?.(rowsProblem(updated));
    const vaultsMap = rowsToVaultsMap(updated);
    onUpdateSpec({ ...spec, vaults: vaultsMap });
  }

  function updateRow(idx: number, patch: Partial<VaultEntry>) {
    const updated = rowsRef.current.map((r, i) =>
      i === idx ? { ...r, ...patch } : r,
    );
    commitRows(updated);
  }

  function addRow() {
    commitRows([...rowsRef.current, { id: nextId(), name: "", priority: "1" }]);
  }

  function removeRow(idx: number) {
    const updated = rowsRef.current.filter((_, i) => i !== idx);
    commitRows(
      updated.length > 0
        ? updated
        : [{ id: nextId(), name: "", priority: "1" }],
    );
  }

  const tokenRef = getTokenRef(spec);

  return (
    <div className="space-y-5">
      <p className="text-sm text-text-muted">
        The 1Password Connect server and the vaults to search. Credentials stay
        in Kubernetes Secrets that must already exist. Enter their names and
        keys here, never the credential itself.
      </p>

      {/* Connect server URL */}
      <Input
        id="op-connect-host"
        label="Connect server URL"
        required
        value={getStr(spec, "connectHost")}
        onChange={(e) => patchTop("connectHost", e.currentTarget.value)}
        placeholder="https://connect.example.com:8080"
        description="Must use https. Private and in-cluster addresses are accepted."
        error={errors.connectHost}
      />

      {/* Connect token secret reference */}
      <div className="space-y-3">
        <div className="flex items-baseline gap-0.5">
          <h3 className="text-sm font-medium text-text-primary">
            Connect token Secret reference
          </h3>
          <span aria-hidden="true" className="text-sm text-danger">
            *
          </span>
        </div>
        <p className="text-xs text-text-muted">
          The Kubernetes Secret that holds the Connect API token.
        </p>
        {errors.auth && <p className="text-sm text-danger">{errors.auth}</p>}
        {errors["auth.secretRef"] && (
          <p className="text-sm text-danger">{errors["auth.secretRef"]}</p>
        )}
        {errors["auth.secretRef.connectTokenSecretRef"] && (
          <p className="text-sm text-danger">
            {errors["auth.secretRef.connectTokenSecretRef"]}
          </p>
        )}
        <div className="grid grid-cols-2 gap-3">
          <Input
            id="op-token-ref-name"
            label="Secret name"
            required
            value={tokenRef.name ?? ""}
            onChange={(e) => patchTokenRef({ name: e.currentTarget.value })}
            placeholder="op-connect-token"
            error={errors["auth.secretRef.connectTokenSecretRef.name"]}
          />
          <Input
            id="op-token-ref-key"
            label="Key"
            required
            value={tokenRef.key ?? ""}
            onChange={(e) => patchTokenRef({ key: e.currentTarget.value })}
            placeholder="token"
            description="The key within the Secret that contains the token value."
            error={errors["auth.secretRef.connectTokenSecretRef.key"]}
          />
        </div>
      </div>

      {/* Vaults map */}
      <div className="space-y-3">
        <div className="flex items-baseline gap-0.5">
          <h3 className="text-sm font-medium text-text-primary">Vaults</h3>
          <span aria-hidden="true" className="text-sm text-danger">
            *
          </span>
        </div>
        <p className="text-xs text-text-muted">
          ESO searches vaults in priority order, lowest number first. At least
          one vault is required.
        </p>
        {errors.vaults && (
          <p className="text-sm text-danger">{errors.vaults}</p>
        )}

        <div className="space-y-2">
          <div className="grid grid-cols-[1fr_7rem_1.5rem] gap-2 text-sm font-medium text-text-secondary">
            <span>Vault name</span>
            <span>Priority</span>
          </div>

          {rows.map((row, idx) => (
            <div
              key={row.id}
              className="grid grid-cols-[1fr_7rem_1.5rem] items-center gap-2"
            >
              <Input
                id={`op-vault-name-${idx}`}
                aria-label={`Vault name, row ${idx + 1}`}
                value={row.name}
                onChange={(e) =>
                  updateRow(idx, {
                    name: e.currentTarget.value,
                  })
                }
                placeholder="production"
              />
              <Input
                id={`op-vault-priority-${idx}`}
                aria-label={`Priority, row ${idx + 1}`}
                value={row.priority}
                onChange={(e) =>
                  updateRow(idx, {
                    priority: e.currentTarget.value,
                  })
                }
                placeholder="1"
              />
              {rows.length > 1 && (
                <RemoveButton
                  onClick={() => removeRow(idx)}
                  title={`Remove vault row ${idx + 1}`}
                />
              )}
            </div>
          ))}
        </div>

        <AddButton onClick={addRow}>Add vault</AddButton>
      </div>
    </div>
  );
}
