import { useState } from "react";
import { Input } from "@/components/ui/Input.tsx";
import type { ProviderFormProps } from "@/lib/eso-types.ts";
import { FORM_CONTROL_CLASS } from "@/lib/wizard-constants.ts";

/**
 * Vault provider form for SecretStoreWizard. Writes into the wizard's
 * `providerSpec: Record<string, unknown>` slot under the shape
 * `{ server, path?, version?, namespace?, auth: { <method>: {...} } }`.
 *
 * v1 supports five auth methods (token / kubernetes / appRole / jwt / cert);
 * additional methods (userPass, ldap, iam, gcp) are accessible via the YAML
 * editor but not driven by guided fields here. Switching auth method clears
 * the previously-entered method so stale fields don't leak into the preview.
 */

type VaultAuthMethod = "token" | "kubernetes" | "appRole" | "jwt" | "cert";

interface SecretRef {
  name?: string;
  key?: string;
}

/** Typed sub-shapes for each Vault auth method block. */
interface VaultAuthSpec {
  token?: { tokenSecretRef?: SecretRef };
  kubernetes?: { mountPath?: string; role?: string };
  appRole?: {
    path?: string;
    roleId?: string;
    roleRef?: SecretRef;
    secretRef?: SecretRef;
  };
  jwt?: { path?: string; role?: string; secretRef?: SecretRef };
  cert?: { clientCert?: SecretRef; secretRef?: SecretRef };
}

/** Typed shape for a Vault provider spec block (spec.provider.vault). */
interface VaultSpec {
  server?: string;
  path?: string;
  version?: string;
  namespace?: string;
  auth?: VaultAuthSpec;
}

const AUTH_METHODS: {
  id: VaultAuthMethod;
  label: string;
  description: string;
}[] = [
  {
    id: "token",
    label: "Token",
    description: "A Vault token loaded from a Kubernetes Secret.",
  },
  {
    id: "kubernetes",
    label: "Kubernetes",
    description:
      "Vault's Kubernetes auth method, using ESO's own service account token.",
  },
  {
    id: "appRole",
    label: "AppRole",
    description: "A RoleID, and a SecretID stored in a Secret.",
  },
  {
    id: "jwt",
    label: "JWT / OIDC",
    description: "A JWT or OIDC token stored in a Secret.",
  },
  {
    id: "cert",
    label: "TLS Cert",
    description: "Mutual TLS with a client certificate.",
  },
];

/** Determine which auth method the spec currently encodes, or "" when none. */
function detectMethod(spec: Record<string, unknown>): VaultAuthMethod | "" {
  const auth = spec.auth as Record<string, unknown> | undefined;
  if (!auth) return "";
  // Iterate AUTH_METHODS (single source of truth) instead of a separate array.
  for (const m of AUTH_METHODS.map((x) => x.id)) {
    if (m in auth) return m;
  }
  return "";
}

/** Read a top-level string field from the spec. */
function getStr(spec: Record<string, unknown>, key: string): string {
  const v = spec[key];
  return typeof v === "string" ? v : "";
}

function getAuthBlock(
  spec: Record<string, unknown>,
  method: VaultAuthMethod,
): Record<string, unknown> {
  const auth = (spec.auth as Record<string, unknown>) ?? {};
  return (auth[method] as Record<string, unknown>) ?? {};
}

export function VaultForm({ spec, errors, onUpdateSpec }: ProviderFormProps) {
  // VaultSpec / VaultAuthSpec interfaces above document the shape; field
  // reads go through getStr() and getAuthBlock() helpers which narrow at
  // each access site rather than via a single top-level cast.

  // Track which auth method's fields are currently shown. Persisted in the
  // spec itself (via detectMethod) so the form survives Back/Next navigation.
  const [method, setMethodState] = useState<VaultAuthMethod | "">(
    detectMethod(spec),
  );

  function patchTop(field: string, value: string) {
    const next = { ...spec };
    if (value === "") delete next[field];
    else next[field] = value;
    onUpdateSpec(next);
  }

  function setMethod(m: VaultAuthMethod) {
    if (method === m) return;
    setMethodState(m);
    // Clear the auth slate; preserve top-level (server/path/version/namespace).
    onUpdateSpec({
      ...spec,
      auth: { [m]: emptyMethodSpec(m) },
    });
  }

  function patchAuth(
    authMethod: VaultAuthMethod,
    patch: Record<string, unknown>,
  ) {
    const auth = (spec.auth as Record<string, unknown>) ?? {};
    const block = (auth[authMethod] as Record<string, unknown>) ?? {};
    onUpdateSpec({
      ...spec,
      auth: { ...auth, [authMethod]: { ...block, ...patch } },
    });
  }

  function patchSecretRef(
    authMethod: VaultAuthMethod,
    refField: string,
    patch: SecretRef,
  ) {
    const block = getAuthBlock(spec, authMethod);
    const existing = (block[refField] as SecretRef) ?? {};
    patchAuth(authMethod, { [refField]: { ...existing, ...patch } });
  }

  return (
    <div className="space-y-5">
      <p className="text-sm text-text-muted">
        Where Vault is and how ESO signs in. Credentials stay in Kubernetes
        Secrets that must already exist. Enter their names and keys here, never
        the credential itself.
      </p>

      {/* Top-level Vault fields */}
      <div className="grid grid-cols-2 gap-4">
        <Input
          id="vault-server"
          label="Server URL"
          required
          value={getStr(spec, "server")}
          onChange={(e) => patchTop("server", e.currentTarget.value)}
          placeholder="https://vault.example.com:8200"
          description="Must use https. Private and in-cluster addresses are accepted."
          error={errors.server}
        />
        <Input
          id="vault-path"
          label="Mount path (optional)"
          value={getStr(spec, "path")}
          onChange={(e) => patchTop("path", e.currentTarget.value)}
          placeholder="secret"
          description="KV mount name. Leave blank for ESO default."
          error={errors.path}
        />
      </div>

      <div className="grid grid-cols-2 gap-4">
        <div className="space-y-1">
          <label
            htmlFor="vault-version"
            className="block text-sm font-medium text-text-secondary"
          >
            KV version
          </label>
          <select
            id="vault-version"
            className={FORM_CONTROL_CLASS}
            value={getStr(spec, "version") || "v2"}
            onChange={(e) => patchTop("version", e.currentTarget.value)}
          >
            <option value="v2">v2 (recommended)</option>
            <option value="v1">v1</option>
          </select>
          {errors.version && (
            <p className="text-sm text-danger">{errors.version}</p>
          )}
        </div>
        <Input
          id="vault-namespace"
          label="Vault namespace (Enterprise)"
          value={getStr(spec, "namespace")}
          onChange={(e) => patchTop("namespace", e.currentTarget.value)}
          placeholder="admin/dev"
          description="Vault Enterprise namespaces only. Leave blank for OSS."
          error={errors.namespace}
        />
      </div>

      {/* Auth method picker */}
      <div className="space-y-3">
        <div className="flex items-baseline gap-0.5">
          <h3 className="text-sm font-medium text-text-primary">
            Authentication method
          </h3>
          <span aria-hidden="true" className="text-sm text-danger">
            *
          </span>
        </div>
        <div className="grid gap-2 sm:grid-cols-3">
          {AUTH_METHODS.map((m) => {
            const active = method === m.id;
            return (
              <button
                key={m.id}
                type="button"
                onClick={() => setMethod(m.id)}
                className={`text-left rounded-lg border p-3 transition-colors ${
                  active
                    ? "border-brand bg-brand/5"
                    : "border-border-primary bg-surface hover:border-brand/50"
                }`}
                aria-pressed={active}
              >
                <div className="font-medium text-text-primary">{m.label}</div>
                <p className="mt-1 text-xs text-text-muted">{m.description}</p>
              </button>
            );
          })}
        </div>
        {errors.auth && <p className="text-sm text-danger">{errors.auth}</p>}
      </div>

      {/* Auth-method-specific fields */}
      {method === "token" && (
        <TokenAuthFields
          block={getAuthBlock(spec, "token")}
          errors={errors}
          onPatchRef={(patch) =>
            patchSecretRef("token", "tokenSecretRef", patch)
          }
        />
      )}
      {method === "kubernetes" && (
        <KubernetesAuthFields
          block={getAuthBlock(spec, "kubernetes")}
          errors={errors}
          onPatch={(patch) => patchAuth("kubernetes", patch)}
        />
      )}
      {method === "appRole" && (
        <AppRoleAuthFields
          block={getAuthBlock(spec, "appRole")}
          errors={errors}
          onPatch={(patch) => patchAuth("appRole", patch)}
          onPatchSecretRef={(patch) =>
            patchSecretRef("appRole", "secretRef", patch)
          }
        />
      )}
      {method === "jwt" && (
        <JWTAuthFields
          block={getAuthBlock(spec, "jwt")}
          errors={errors}
          onPatch={(patch) => patchAuth("jwt", patch)}
          onPatchSecretRef={(patch) =>
            patchSecretRef("jwt", "secretRef", patch)
          }
        />
      )}
      {method === "cert" && (
        <CertAuthFields
          block={getAuthBlock(spec, "cert")}
          errors={errors}
          onPatchClientCert={(patch) =>
            patchSecretRef("cert", "clientCert", patch)
          }
          onPatchSecretRef={(patch) =>
            patchSecretRef("cert", "secretRef", patch)
          }
        />
      )}
    </div>
  );
}

/** Initial empty block for a freshly-selected auth method. The wizard's
 *  validator rejects empty blocks so the user must populate before preview. */
function emptyMethodSpec(m: VaultAuthMethod): Record<string, unknown> {
  switch (m) {
    case "token":
      return { tokenSecretRef: {} };
    case "kubernetes":
      return {};
    case "appRole":
      return { secretRef: {} };
    case "jwt":
      return { secretRef: {} };
    case "cert":
      return { clientCert: {}, secretRef: {} };
  }
}

// --- Per-method field components ---------------------------------------

interface TokenAuthFieldsProps {
  block: Record<string, unknown>;
  errors: Record<string, string>;
  onPatchRef: (patch: SecretRef) => void;
}

function TokenAuthFields({ block, errors, onPatchRef }: TokenAuthFieldsProps) {
  const ref = (block.tokenSecretRef as SecretRef) ?? {};
  return (
    <div className="space-y-3">
      <h4 className="text-sm font-medium text-text-secondary">
        Token Secret reference
      </h4>
      <div className="grid grid-cols-2 gap-3">
        <Input
          id="vault-token-ref-name"
          label="Secret name"
          required
          value={ref.name ?? ""}
          onChange={(e) => onPatchRef({ name: e.currentTarget.value })}
          placeholder="vault-token"
          error={errors["auth.token.tokenSecretRef.name"]}
        />
        <Input
          id="vault-token-ref-key"
          label="Key"
          required
          value={ref.key ?? ""}
          onChange={(e) => onPatchRef({ key: e.currentTarget.value })}
          placeholder="token"
          error={errors["auth.token.tokenSecretRef.key"]}
        />
      </div>
    </div>
  );
}

interface KubernetesAuthFieldsProps {
  block: Record<string, unknown>;
  errors: Record<string, string>;
  onPatch: (patch: Record<string, unknown>) => void;
}

function KubernetesAuthFields({
  block,
  errors,
  onPatch,
}: KubernetesAuthFieldsProps) {
  const mountPath = (block.mountPath as string) ?? "";
  const role = (block.role as string) ?? "";
  return (
    <div className="space-y-3">
      <h4 className="text-sm font-medium text-text-secondary">
        Kubernetes auth
      </h4>
      <div className="grid grid-cols-2 gap-3">
        <Input
          id="vault-k8s-mount"
          label="Mount path"
          required
          value={mountPath}
          onChange={(e) => onPatch({ mountPath: e.currentTarget.value })}
          placeholder="kubernetes"
          description="The Vault auth path where Kubernetes auth is enabled."
          error={errors["auth.kubernetes.mountPath"]}
        />
        <Input
          id="vault-k8s-role"
          label="Role"
          required
          value={role}
          onChange={(e) => onPatch({ role: e.currentTarget.value })}
          placeholder="my-app"
          description="Vault role bound to ESO's service account."
          error={errors["auth.kubernetes.role"]}
        />
      </div>
    </div>
  );
}

interface AppRoleAuthFieldsProps {
  block: Record<string, unknown>;
  errors: Record<string, string>;
  onPatch: (patch: Record<string, unknown>) => void;
  onPatchSecretRef: (patch: SecretRef) => void;
}

function AppRoleAuthFields({
  block,
  errors,
  onPatch,
  onPatchSecretRef,
}: AppRoleAuthFieldsProps) {
  const path = (block.path as string) ?? "";
  const roleId = (block.roleId as string) ?? "";
  const secretRef = (block.secretRef as SecretRef) ?? {};
  return (
    <div className="space-y-3">
      <h4 className="text-sm font-medium text-text-secondary">AppRole auth</h4>
      <div className="grid grid-cols-2 gap-3">
        <Input
          id="vault-approle-path"
          label="Auth path"
          required
          value={path}
          onChange={(e) => onPatch({ path: e.currentTarget.value })}
          placeholder="approle"
          error={errors["auth.appRole.path"]}
        />
        <Input
          id="vault-approle-roleid"
          label="Role ID"
          required
          value={roleId}
          onChange={(e) => onPatch({ roleId: e.currentTarget.value })}
          placeholder="abc-123-…"
          description="The RoleID itself, from auth/approle/role/NAME/role-id."
          error={errors["auth.appRole.roleId"]}
        />
      </div>
      <h4 className="text-sm font-medium text-text-secondary">
        SecretID Secret reference
      </h4>
      <div className="grid grid-cols-2 gap-3">
        <Input
          id="vault-approle-ref-name"
          label="Secret name"
          required
          value={secretRef.name ?? ""}
          onChange={(e) => onPatchSecretRef({ name: e.currentTarget.value })}
          placeholder="approle-secret"
          error={errors["auth.appRole.secretRef.name"]}
        />
        <Input
          id="vault-approle-ref-key"
          label="Key"
          required
          value={secretRef.key ?? ""}
          onChange={(e) => onPatchSecretRef({ key: e.currentTarget.value })}
          placeholder="secret-id"
          error={errors["auth.appRole.secretRef.key"]}
        />
      </div>
    </div>
  );
}

interface JWTAuthFieldsProps {
  block: Record<string, unknown>;
  errors: Record<string, string>;
  onPatch: (patch: Record<string, unknown>) => void;
  onPatchSecretRef: (patch: SecretRef) => void;
}

function JWTAuthFields({
  block,
  errors,
  onPatch,
  onPatchSecretRef,
}: JWTAuthFieldsProps) {
  const path = (block.path as string) ?? "";
  const role = (block.role as string) ?? "";
  const secretRef = (block.secretRef as SecretRef) ?? {};
  return (
    <div className="space-y-3">
      <h4 className="text-sm font-medium text-text-secondary">
        JWT / OIDC auth
      </h4>
      <div className="grid grid-cols-2 gap-3">
        <Input
          id="vault-jwt-path"
          label="Auth path"
          required
          value={path}
          onChange={(e) => onPatch({ path: e.currentTarget.value })}
          placeholder="jwt"
          error={errors["auth.jwt.path"]}
        />
        <Input
          id="vault-jwt-role"
          label="Role (optional)"
          value={role}
          onChange={(e) => onPatch({ role: e.currentTarget.value })}
          placeholder="my-role"
        />
      </div>
      <h4 className="text-sm font-medium text-text-secondary">
        JWT Secret reference
      </h4>
      <div className="grid grid-cols-2 gap-3">
        <Input
          id="vault-jwt-ref-name"
          label="Secret name"
          required
          value={secretRef.name ?? ""}
          onChange={(e) => onPatchSecretRef({ name: e.currentTarget.value })}
          placeholder="jwt-token"
          error={errors["auth.jwt.secretRef.name"]}
        />
        <Input
          id="vault-jwt-ref-key"
          label="Key"
          required
          value={secretRef.key ?? ""}
          onChange={(e) => onPatchSecretRef({ key: e.currentTarget.value })}
          placeholder="jwt"
          error={errors["auth.jwt.secretRef.key"]}
        />
      </div>
    </div>
  );
}

interface CertAuthFieldsProps {
  block: Record<string, unknown>;
  errors: Record<string, string>;
  onPatchClientCert: (patch: SecretRef) => void;
  onPatchSecretRef: (patch: SecretRef) => void;
}

function CertAuthFields({
  block,
  errors,
  onPatchClientCert,
  onPatchSecretRef,
}: CertAuthFieldsProps) {
  const clientCert = (block.clientCert as SecretRef) ?? {};
  const secretRef = (block.secretRef as SecretRef) ?? {};
  return (
    <div className="space-y-4">
      <div>
        <h4 className="text-sm font-medium text-text-secondary mb-2">
          Client certificate
        </h4>
        <div className="grid grid-cols-2 gap-3">
          <Input
            id="vault-cert-cert-name"
            label="Secret name"
            required
            value={clientCert.name ?? ""}
            onChange={(e) =>
              onPatchClientCert({
                name: e.currentTarget.value,
              })
            }
            placeholder="vault-client-cert"
            error={errors["auth.cert.clientCert.name"]}
          />
          <Input
            id="vault-cert-cert-key"
            label="Key"
            required
            value={clientCert.key ?? ""}
            onChange={(e) => onPatchClientCert({ key: e.currentTarget.value })}
            placeholder="tls.crt"
            error={errors["auth.cert.clientCert.key"]}
          />
        </div>
      </div>
      <div>
        <h4 className="text-sm font-medium text-text-secondary mb-2">
          Client key
        </h4>
        <div className="grid grid-cols-2 gap-3">
          <Input
            id="vault-cert-key-name"
            label="Secret name"
            required
            value={secretRef.name ?? ""}
            onChange={(e) => onPatchSecretRef({ name: e.currentTarget.value })}
            placeholder="vault-client-key"
            error={errors["auth.cert.secretRef.name"]}
          />
          <Input
            id="vault-cert-key-key"
            label="Key"
            required
            value={secretRef.key ?? ""}
            onChange={(e) => onPatchSecretRef({ key: e.currentTarget.value })}
            placeholder="tls.key"
            error={errors["auth.cert.secretRef.key"]}
          />
        </div>
      </div>
    </div>
  );
}
