import { Input } from "@/components/ui/Input.tsx";
import { NamespaceSelect } from "@/components/ui/NamespaceSelect.tsx";
import { Select } from "@/components/ui/Select.tsx";
import type { Issuer } from "@/lib/certmanager-types.ts";
import type { CertificateWizardForm } from "@/src/islands/CertificateWizard.tsx";

interface CertificateFormProps {
  form: CertificateWizardForm;
  errors: Record<string, string>;
  issuers: Issuer[];
  issuersLoading: boolean;
  issuersFailed?: boolean;
  namespaces: string[];
  onUpdate: (field: string, value: unknown) => void;
  onUpdatePrivateKey: (field: string, value: unknown) => void;
}

const PRIVATE_KEY_ALGORITHMS = ["RSA", "ECDSA", "Ed25519"] as const;
const RSA_SIZES = [2048, 3072, 4096];
const ECDSA_SIZES = [256, 384, 521];
const ROTATION_POLICIES = ["Always", "Never"] as const;

export function CertificateForm({
  form,
  errors,
  issuers,
  issuersLoading,
  issuersFailed,
  namespaces,
  onUpdate,
  onUpdatePrivateKey,
}: CertificateFormProps) {
  const issuerOptionValue = (iss: Issuer) =>
    `${iss.scope === "Cluster" ? "ClusterIssuer" : "Issuer"}:${iss.name}`;

  const sizeOptions =
    form.privateKey.algorithm === "ECDSA" ? ECDSA_SIZES : RSA_SIZES;

  const clusterIssuers = issuers.filter((i) => i.scope === "Cluster");
  // An Issuer only signs Certificates in its own namespace.
  const namespacedIssuers = issuers.filter(
    (i) => i.scope === "Namespaced" && i.namespace === form.namespace,
  );
  const noIssuers =
    !issuersLoading &&
    !issuersFailed &&
    clusterIssuers.length + namespacedIssuers.length === 0;

  return (
    <div className="space-y-5">
      <div className="grid grid-cols-2 gap-4">
        <Input
          id="cert-name"
          label="Name"
          required
          value={form.name}
          onChange={(e) =>
            onUpdate("name", (e.currentTarget as HTMLInputElement).value)
          }
          placeholder="example-com-tls"
          error={errors.name}
        />

        <NamespaceSelect
          value={form.namespace}
          namespaces={namespaces}
          error={errors.namespace}
          onChange={(ns) => onUpdate("namespace", ns)}
        />
      </div>

      <Input
        id="cert-secret-name"
        label="Secret name"
        required
        value={form.secretName}
        onChange={(e) =>
          onUpdate("secretName", (e.currentTarget as HTMLInputElement).value)
        }
        placeholder="example-com-tls"
        description="Secret where cert-manager will write the issued TLS certificate and private key."
        error={errors.secretName}
      />

      <Select
        id="cert-issuer"
        label="Issuer"
        required
        value={form.issuerRefValue}
        onChange={(e) =>
          onUpdate(
            "issuerRefValue",
            (e.currentTarget as HTMLSelectElement).value,
          )
        }
        disabled={issuersLoading}
        description={
          issuersFailed
            ? "Could not list issuers."
            : noIssuers
              ? "No Issuer in this namespace and no ClusterIssuer."
              : undefined
        }
        error={errors.issuerRef}
      >
        <option value="">
          {issuersLoading ? "Loading issuers…" : "Select an issuer"}
        </option>
        {clusterIssuers.length > 0 && (
          <optgroup label="ClusterIssuers">
            {clusterIssuers.map((i) => (
              <option key={i.uid} value={issuerOptionValue(i)}>
                {i.name} ({i.type})
              </option>
            ))}
          </optgroup>
        )}
        {namespacedIssuers.length > 0 && (
          <optgroup label="Issuers in this namespace">
            {namespacedIssuers.map((i) => (
              <option key={i.uid} value={issuerOptionValue(i)}>
                {i.name} ({i.type})
              </option>
            ))}
          </optgroup>
        )}
      </Select>

      <Input
        id="cert-dns-names"
        label="DNS names"
        value={form.dnsNamesInput}
        onChange={(e) =>
          onUpdate("dnsNamesInput", (e.currentTarget as HTMLInputElement).value)
        }
        placeholder="example.com, www.example.com"
        description="Comma-separated. At least one DNS name or a common name is required."
        error={errors.dnsNames}
      />

      <Input
        id="cert-common-name"
        label="Common name"
        value={form.commonName}
        onChange={(e) =>
          onUpdate("commonName", (e.currentTarget as HTMLInputElement).value)
        }
        placeholder="example.com"
      />

      <details className="rounded-md border border-border-primary bg-surface p-4">
        <summary className="cursor-pointer text-sm font-medium text-text-primary">
          Advanced options
        </summary>

        <div className="mt-4 space-y-4">
          <div className="grid grid-cols-2 gap-4">
            <Input
              id="cert-duration"
              label="Duration"
              value={form.duration}
              onChange={(e) =>
                onUpdate(
                  "duration",
                  (e.currentTarget as HTMLInputElement).value,
                )
              }
              placeholder="2160h"
              description="Default 2160h (90 days)."
              error={errors.duration}
            />
            <Input
              id="cert-renew-before"
              label="Renew before"
              value={form.renewBefore}
              onChange={(e) =>
                onUpdate(
                  "renewBefore",
                  (e.currentTarget as HTMLInputElement).value,
                )
              }
              placeholder="360h"
              description="Default 360h (15 days)."
              error={errors.renewBefore}
            />
          </div>

          <div className="grid grid-cols-3 gap-4">
            <Select
              id="cert-pk-algorithm"
              label="Algorithm"
              value={form.privateKey.algorithm}
              onChange={(e) =>
                onUpdatePrivateKey(
                  "algorithm",
                  (e.currentTarget as HTMLSelectElement).value,
                )
              }
              options={PRIVATE_KEY_ALGORITHMS.map((a) => ({
                value: a,
                label: a,
              }))}
            />
            <Select
              id="cert-pk-size"
              label="Key size"
              value={String(form.privateKey.size)}
              onChange={(e) =>
                onUpdatePrivateKey(
                  "size",
                  Number((e.currentTarget as HTMLSelectElement).value),
                )
              }
              disabled={form.privateKey.algorithm === "Ed25519"}
              options={sizeOptions.map((s) => ({
                value: String(s),
                label: String(s),
              }))}
            />
            <Select
              id="cert-pk-rotation"
              label="Rotation"
              value={form.privateKey.rotationPolicy}
              onChange={(e) =>
                onUpdatePrivateKey(
                  "rotationPolicy",
                  (e.currentTarget as HTMLSelectElement).value,
                )
              }
              options={ROTATION_POLICIES.map((p) => ({ value: p, label: p }))}
            />
          </div>

          <div>
            <label className="inline-flex items-center gap-2 text-sm text-text-primary">
              <input
                type="checkbox"
                checked={form.isCA}
                onChange={(e) =>
                  onUpdate(
                    "isCA",
                    (e.currentTarget as HTMLInputElement).checked,
                  )
                }
              />
              <span>
                Issue as a CA certificate (
                <span className="font-mono">isCA</span>)
              </span>
            </label>
          </div>
        </div>
      </details>
    </div>
  );
}
